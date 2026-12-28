// Copyright (c) 2025 Electronic Arts Inc. All rights reserved.

package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	doltv1alpha "github.com/electronicarts/doltdb-operator/api/v1alpha"
	"github.com/electronicarts/doltdb-operator/pkg/builder"
	"github.com/electronicarts/doltdb-operator/pkg/conditions"
	"github.com/electronicarts/doltdb-operator/pkg/controller/statefulset"
	"github.com/electronicarts/doltdb-operator/pkg/patch"
	"github.com/electronicarts/doltdb-operator/pkg/pvc"
	stsobj "github.com/electronicarts/doltdb-operator/pkg/statefulset"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	klabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const requeueInterval = 1 * time.Second

type Reconciler struct {
	client.Client
	statefulsetReconciler *statefulset.Reconciler
}

// NewReconciler creates a new with the given client.
func NewReconciler(client client.Client, statefulsetReconciler *statefulset.Reconciler) *Reconciler {
	return &Reconciler{
		Client:                client,
		statefulsetReconciler: statefulsetReconciler,
	}
}

func shouldReconcileStorage(doltdb *doltv1alpha.DoltDB) bool {
	if doltdb.IsUpdating() ||
		doltdb.IsSwitchingPrimary() {
		return false
	}
	return true
}

// Reconcile grows the storage of a DoltDB. Since volumeClaimTemplates are immutable, a resize patches the in-use PVCs,
// orphan-deletes the StatefulSet (leaving its pods running) and recreates it with the new size.
//
// Once a resize has started (StorageResized=False), it is driven by waitForStorageResize, which converges on the
// current spec.storage.size rather than the size the resize started with, so the size may change mid-resize.
func (r *Reconciler) Reconcile(ctx context.Context, doltdb *doltv1alpha.DoltDB) (ctrl.Result, error) {
	if !shouldReconcileStorage(doltdb) {
		return ctrl.Result{}, nil
	}
	if doltdb.IsResizingStorage() {
		return r.waitForStorageResize(ctx, doltdb)
	}

	key := client.ObjectKeyFromObject(doltdb)
	var existingSts appsv1.StatefulSet
	if err := r.Get(ctx, key, &existingSts); err != nil {
		return ctrl.Result{}, err
	}

	existingSize := stsobj.GetStorageSize(&existingSts, builder.DoltDataVolume)
	desiredSize := doltdb.Spec.Storage.Size
	if existingSize == nil {
		return ctrl.Result{}, errors.New("invalid existing storage size")
	}
	if desiredSize == nil {
		return ctrl.Result{}, errors.New("invalid desired storage size")
	}
	sizeCmp := desiredSize.Cmp(*existingSize)
	if sizeCmp == 0 {
		return ctrl.Result{}, nil
	}
	if sizeCmp < 0 {
		return ctrl.Result{}, fmt.Errorf("cannot decrease storage size from '%s' to '%s'", existingSize, desiredSize)
	}
	return r.startStorageResize(ctx, doltdb, &existingSts, *desiredSize)
}

// startStorageResize grows the in-use PVCs and orphan-deletes the StatefulSet so that it can be recreated with the
// new size. It is idempotent, so it is safe to re-run after an interrupted reconcile or against a stale cache.
func (r *Reconciler) startStorageResize(ctx context.Context, doltdb *doltv1alpha.DoltDB, sts *appsv1.StatefulSet,
	size resource.Quantity) (ctrl.Result, error) {
	if !doltdb.IsResizingStorage() {
		if err := patch.PatchStatus(ctx, r.Client, doltdb, func(status *doltv1alpha.DoltDBStatus) error {
			conditions.SetReadyStorageResizing(status)
			return nil
		}); err != nil {
			return ctrl.Result{}, fmt.Errorf("error patching status: %w", err)
		}
	}

	if err := r.resizeInUsePVCs(ctx, doltdb, size); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.deleteStatefulSetOrphan(ctx, sts); err != nil {
		if apierrors.IsConflict(err) {
			// The UID precondition failed: the StatefulSet read from the cache has already been replaced.
			return ctrl.Result{RequeueAfter: requeueInterval}, nil
		}
		return ctrl.Result{}, err
	}

	if !doltdb.IsWaitingForStorageResize() {
		if err := patch.PatchStatus(ctx, r.Client, doltdb, func(status *doltv1alpha.DoltDBStatus) error {
			conditions.SetReadyWaitingStorageResize(status)
			return nil
		}); err != nil {
			return ctrl.Result{}, fmt.Errorf("error patching status: %w", err)
		}
	}
	return ctrl.Result{RequeueAfter: requeueInterval}, nil
}

// resizeInUsePVCs grows the storage request of the DoltDB PVCs to size. PVCs that are already at least that large are
// left untouched, since PVCs cannot shrink and re-patching them is unnecessary.
func (r *Reconciler) resizeInUsePVCs(ctx context.Context, doltdb *doltv1alpha.DoltDB, size resource.Quantity) error {
	if !ptr.Deref(doltdb.Spec.Storage.ResizeInUseVolumes, true) {
		return nil
	}

	pvcs, err := r.getStoragePVCs(ctx, doltdb)
	if err != nil {
		return err
	}
	for i := range pvcs {
		p := &pvcs[i]
		current := p.Spec.Resources.Requests[corev1.ResourceStorage]
		if current.Cmp(size) >= 0 {
			continue
		}
		pvcPatch := client.MergeFrom(p.DeepCopy())
		if p.Spec.Resources.Requests == nil {
			p.Spec.Resources.Requests = corev1.ResourceList{}
		}
		p.Spec.Resources.Requests[corev1.ResourceStorage] = size
		if err := r.Patch(ctx, p, pvcPatch); err != nil {
			return fmt.Errorf("error patching PVC '%s': %w", p.Name, err)
		}
	}
	return nil
}

// deleteStatefulSetOrphan deletes the StatefulSet while leaving its pods running. It is a no-op when an orphan
// deletion is already in progress. Any other in-progress deletion (e.g. foreground) is re-issued with the orphan
// policy, which the API server applies to the pending deletion, so the pods are not cascade-deleted.
func (r *Reconciler) deleteStatefulSetOrphan(ctx context.Context, sts *appsv1.StatefulSet) error {
	if controllerutil.ContainsFinalizer(sts, metav1.FinalizerOrphanDependents) {
		return nil
	}
	opts := []client.DeleteOption{client.PropagationPolicy(metav1.DeletePropagationOrphan)}
	if sts.UID != "" {
		// Only delete the StatefulSet that was inspected, never one that was recreated after the (cached) read.
		opts = append(opts, client.Preconditions{UID: ptr.To(sts.UID)})
	}
	if err := r.Delete(ctx, sts, opts...); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("error deleting StatefulSet: %w", err)
	}
	return nil
}

// waitForStorageResize drives a started resize to completion: it waits for the old StatefulSet to be deleted,
// recreates it, waits for the PVCs to finish resizing and for the StatefulSet to be ready, and then marks the storage
// as resized. If the StatefulSet is smaller than spec.storage.size, either because the resize was interrupted
// before the StatefulSet was deleted or because the size grew again after it was recreated, the resize is restarted.
func (r *Reconciler) waitForStorageResize(ctx context.Context, doltdb *doltv1alpha.DoltDB) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.V(1).Info("Waiting for storage resize")

	desiredSize := doltdb.Spec.Storage.Size
	if desiredSize == nil {
		return ctrl.Result{}, errors.New("invalid desired storage size")
	}

	var sts appsv1.StatefulSet
	if err := r.Get(ctx, client.ObjectKeyFromObject(doltdb), &sts); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("error getting StatefulSet: %w", err)
		}
		return r.recreateStatefulSet(ctx, doltdb, *desiredSize)
	}
	if !sts.DeletionTimestamp.IsZero() {
		logger.V(1).Info("Waiting for old StatefulSet to be deleted")
		return ctrl.Result{RequeueAfter: requeueInterval}, nil
	}

	existingSize := stsobj.GetStorageSize(&sts, builder.DoltDataVolume)
	if existingSize == nil {
		return ctrl.Result{}, errors.New("invalid existing storage size")
	}
	if existingSize.Cmp(*desiredSize) < 0 {
		logger.V(1).Info("StatefulSet storage is smaller than desired, resizing", "existing", existingSize, "desired", desiredSize)
		return r.startStorageResize(ctx, doltdb, &sts, *desiredSize)
	}

	if ptr.Deref(doltdb.Spec.Storage.ResizeInUseVolumes, true) && ptr.Deref(doltdb.Spec.Storage.WaitForVolumeResize, true) {
		pvcs, err := r.getStoragePVCs(ctx, doltdb)
		if err != nil {
			return ctrl.Result{}, err
		}
		for _, p := range pvcs {
			if pvc.IsResizing(&p) {
				logger.V(1).Info("Waiting for PVC resize", "pvc", p.Name)
				return ctrl.Result{RequeueAfter: requeueInterval}, nil
			}
		}
	}

	if sts.Status.ReadyReplicas != doltdb.Spec.Replicas {
		logger.V(1).Info(
			"Waiting for StatefulSet ready",
			"ready-replicas", sts.Status.ReadyReplicas,
			"expected-replicas", doltdb.Spec.Replicas,
		)
		return ctrl.Result{RequeueAfter: requeueInterval}, nil
	}

	if err := patch.PatchStatus(ctx, r.Client, doltdb, func(status *doltv1alpha.DoltDBStatus) error {
		conditions.SetReadyStorageResized(status)
		return nil
	}); err != nil {
		return ctrl.Result{}, fmt.Errorf("error patching status: %w", err)
	}
	return ctrl.Result{}, nil
}

// recreateStatefulSet recreates the orphan-deleted StatefulSet from the current spec. The PVCs are grown to the
// current size first, since spec.storage.size may have grown after they were patched, and the new
// volumeClaimTemplates must not be larger than the existing PVCs.
func (r *Reconciler) recreateStatefulSet(ctx context.Context, doltdb *doltv1alpha.DoltDB,
	size resource.Quantity) (ctrl.Result, error) {
	log.FromContext(ctx).V(1).Info("Recreating StatefulSet for storage resize")

	if err := r.resizeInUsePVCs(ctx, doltdb, size); err != nil {
		return ctrl.Result{}, err
	}
	if result, err := r.statefulsetReconciler.Reconcile(ctx, doltdb); !result.IsZero() || err != nil {
		return result, err
	}
	return ctrl.Result{RequeueAfter: requeueInterval}, nil
}

func (r *Reconciler) getStoragePVCs(ctx context.Context, doltdb *doltv1alpha.DoltDB) ([]corev1.PersistentVolumeClaim, error) {
	pvcList := corev1.PersistentVolumeClaimList{}
	listOpts := client.ListOptions{
		LabelSelector: klabels.SelectorFromSet(
			builder.NewLabelsBuilder().
				WithDoltSelectorLabels(doltdb).
				Build(),
		),
		Namespace: doltdb.GetNamespace(),
	}
	if err := r.List(ctx, &pvcList, &listOpts); err != nil {
		return nil, fmt.Errorf("error listing PVCs: %v", err)
	}
	return pvcList.Items, nil
}
