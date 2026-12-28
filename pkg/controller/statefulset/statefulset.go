// Copyright (c) 2025 Electronic Arts Inc. All rights reserved.

package statefulset

import (
	"context"
	"errors"
	"fmt"
	"slices"

	doltv1alpha "github.com/electronicarts/doltdb-operator/api/v1alpha"
	"github.com/electronicarts/doltdb-operator/pkg/builder"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Reconcile ensures that the desired StatefulSet is present in the cluster.
// If the StatefulSet does not exist, it will be created. If it exists, it will be updated if shouldUpdate is true.
func (r *Reconciler) Reconcile(ctx context.Context, doltdb *doltv1alpha.DoltDB) (ctrl.Result, error) {
	return r.reconcileStatefulSet(ctx, doltdb)
}

// ReconcileWithUpdates ensures that the desired StatefulSet is present in the cluster.
// If the StatefulSet does not exist, it will be created. If it exists, it will be patched
// and, if unowned (and doltdb is not being deleted), adopted with doltdb as controller owner.
func (r *Reconciler) ReconcileWithUpdates(
	ctx context.Context,
	doltdb *doltv1alpha.DoltDB,
	desiredSts *appsv1.StatefulSet,
) error {
	_, err := r.reconcileWithUpdates(ctx, doltdb, desiredSts)
	return err
}

func (r *Reconciler) reconcileWithUpdates(
	ctx context.Context,
	doltdb *doltv1alpha.DoltDB,
	desiredSts *appsv1.StatefulSet,
) (*appsv1.StatefulSet, error) {
	key := client.ObjectKeyFromObject(desiredSts)
	var existingSts appsv1.StatefulSet
	if err := r.Get(ctx, key, &existingSts); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("error getting StatefulSet: %w", err)
		}

		if err := r.Create(ctx, desiredSts); err != nil {
			return nil, fmt.Errorf("error creating StatefulSet: %w", err)
		}
		return desiredSts, nil
	}

	// Use optimistic locking so patching metadata.ownerReferences cannot silently overwrite
	// owner references added concurrently after the cached Get.
	patch := client.MergeFromWithOptions(existingSts.DeepCopy(), client.MergeFromWithOptimisticLock{})
	existingSts.Spec.Template = desiredSts.Spec.Template
	existingSts.Spec.UpdateStrategy = desiredSts.Spec.UpdateStrategy
	existingSts.Spec.Replicas = desiredSts.Spec.Replicas

	adopted, err := r.ensureControllerReference(ctx, doltdb, &existingSts)
	if err != nil {
		return nil, err
	}

	if err := r.Patch(ctx, &existingSts, patch); err != nil {
		return nil, err
	}

	if adopted {
		log.FromContext(ctx).Info(
			"Adopted StatefulSet by setting controller ownerReference",
			"statefulset", existingSts.Name,
			"owner", doltdb.Name,
		)
		if r.recorder != nil {
			r.recorder.Eventf(
				doltdb,
				corev1.EventTypeNormal,
				"StatefulSetAdopted",
				"Adopted StatefulSet %q by setting controller ownerReference",
				existingSts.Name,
			)
		}
	}

	return &existingSts, nil
}

// ensureControllerReference sets doltdb as the controller ownerReference on existingSts when
// doltdb is active (not being deleted). It delegates to controllerutil.SetControllerReference so
// matching is consistent with StatefulSet creation and an existing different controller is never
// replaced. It returns true if existingSts.OwnerReferences was modified.
func (r *Reconciler) ensureControllerReference(
	ctx context.Context,
	doltdb *doltv1alpha.DoltDB,
	existingSts *appsv1.StatefulSet,
) (bool, error) {
	if doltdb == nil || !doltdb.DeletionTimestamp.IsZero() {
		return false, nil
	}

	before := slices.Clone(existingSts.OwnerReferences)
	if err := controllerutil.SetControllerReference(doltdb, existingSts, r.Scheme()); err != nil {
		var alreadyOwned *controllerutil.AlreadyOwnedError
		if errors.As(err, &alreadyOwned) {
			log.FromContext(ctx).V(1).Info(
				"StatefulSet already has a different controller ownerReference; skipping adoption",
				"statefulset", existingSts.Name,
				"existingOwner", alreadyOwned.Owner.Name,
				"existingOwnerKind", alreadyOwned.Owner.Kind,
				"desiredOwner", doltdb.Name,
			)
			if r.recorder != nil {
				r.recorder.Eventf(
					doltdb,
					corev1.EventTypeWarning,
					"StatefulSetAlreadyOwned",
					"StatefulSet %q is already controlled by %s %q; skipping ownership adoption",
					existingSts.Name,
					alreadyOwned.Owner.Kind,
					alreadyOwned.Owner.Name,
				)
			}
			return false, nil
		}
		return false, fmt.Errorf("error setting controller reference on StatefulSet: %w", err)
	}

	return !equality.Semantic.DeepEqual(before, existingSts.OwnerReferences), nil
}

// getConfigMapHash fetches the ConfigMap for the DoltDB and computes its content hash.
// This hash is used in pod template annotations to trigger pod restarts when ConfigMap changes.
func (r *Reconciler) getConfigMapHash(ctx context.Context, doltdb *doltv1alpha.DoltDB) (string, error) {
	var configMap corev1.ConfigMap
	configMapKey := doltdb.DefaultConfigMapKey()
	if err := r.Get(ctx, configMapKey, &configMap); err != nil {
		if apierrors.IsNotFound(err) {
			// ConfigMap not yet created, return empty hash
			return "", nil
		}
		return "", fmt.Errorf("error getting ConfigMap: %w", err)
	}
	return builder.HashConfigMapData(configMap.Data), nil
}

func (r *Reconciler) reconcileStatefulSet(ctx context.Context, doltdb *doltv1alpha.DoltDB) (ctrl.Result, error) {
	// Skip StatefulSet reconciliation while DoltDB is terminating (for example during
	// `kubectl delete --cascade=orphan`, where GC strips ownerReferences while DoltDB
	// still holds the orphan finalizer).
	if !doltdb.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	key := client.ObjectKeyFromObject(doltdb)

	// Get the ConfigMap hash to include in pod template annotations
	configMapHash, err := r.getConfigMapHash(ctx, doltdb)
	if err != nil {
		return ctrl.Result{}, err
	}

	desiredSts, err := r.builder.BuildDoltStatefulSet(key, doltdb, configMapHash)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("error building StatefulSet: %w", err)
	}

	sts, err := r.reconcileWithUpdates(ctx, doltdb, desiredSts)
	if err != nil {
		// Conflict: the cached StatefulSet is stale. AlreadyExists: the cache has not yet observed a StatefulSet
		// created by an earlier reconcile. Either way, retry once the cache has caught up.
		if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, fmt.Errorf("error reconciling StatefulSet: %w", err)
	}

	if result, err := r.reconcileUpdates(ctx, doltdb, sts); !result.IsZero() || err != nil {
		return result, err
	}
	return ctrl.Result{}, nil
}
