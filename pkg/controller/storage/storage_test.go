// Copyright (c) 2025 Electronic Arts Inc. All rights reserved.

package storage

import (
	"context"
	"testing"
	"time"

	doltv1alpha "github.com/electronicarts/doltdb-operator/api/v1alpha"
	"github.com/electronicarts/doltdb-operator/pkg/builder"
	"github.com/electronicarts/doltdb-operator/pkg/conditions"
	"github.com/electronicarts/doltdb-operator/pkg/controller/statefulset"
	stsobj "github.com/electronicarts/doltdb-operator/pkg/statefulset"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, doltv1alpha.AddToScheme(scheme))
	return scheme
}

func newTestDoltDB(size string) *doltv1alpha.DoltDB {
	return &doltv1alpha.DoltDB{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-doltdb",
			Namespace: "default",
			UID:       types.UID("dolt-uid"),
		},
		Spec: doltv1alpha.DoltDBSpec{
			EngineVersion: "2.4.1",
			Replicas:      1,
			Storage: doltv1alpha.Storage{
				Size: ptr.To(resource.MustParse(size)),
			},
		},
	}
}

func newTestStatefulSet(doltdb *doltv1alpha.DoltDB, size string, readyReplicas int32) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      doltdb.Name,
			Namespace: doltdb.Namespace,
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(doltdb.Spec.Replicas),
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: builder.DoltDataVolume,
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse(size),
							},
						},
					},
				},
			},
		},
		Status: appsv1.StatefulSetStatus{
			Replicas:      doltdb.Spec.Replicas,
			ReadyReplicas: readyReplicas,
		},
	}
}

func newTestPVC(doltdb *doltv1alpha.DoltDB, size string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "data-my-doltdb-0",
			Namespace: doltdb.Namespace,
			Labels:    builder.NewLabelsBuilder().WithDoltSelectorLabels(doltdb).Build(),
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse(size),
				},
			},
		},
	}
}

// orphanDeleteClient simulates how the API server and informer cache behave around an orphan delete of a
// StatefulSet: Delete marks the StatefulSet as terminating with the orphan finalizer (bumping ResourceVersion)
// instead of removing it, a repeated Delete of a terminating StatefulSet is accepted without changes, and Get can
// serve a stale or missing StatefulSet to simulate informer cache lag.
type orphanDeleteClient struct {
	client.Client
	// lagAfterDelete makes Get keep serving the pre-delete StatefulSet after Delete, until staleSts is cleared.
	lagAfterDelete bool
	staleSts       *appsv1.StatefulSet
	// hideSts makes Get return NotFound for StatefulSets, as if the cache had not observed a created StatefulSet.
	hideSts bool

	deleteCalls       int
	deletePropagation *metav1.DeletionPropagation
}

func (c *orphanDeleteClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if sts, ok := obj.(*appsv1.StatefulSet); ok {
		if c.hideSts {
			return apierrors.NewNotFound(appsv1.Resource("statefulsets"), key.Name)
		}
		if c.staleSts != nil && key == client.ObjectKeyFromObject(c.staleSts) {
			c.staleSts.DeepCopyInto(sts)
			return nil
		}
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *orphanDeleteClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	sts, ok := obj.(*appsv1.StatefulSet)
	if !ok {
		return c.Client.Delete(ctx, obj, opts...)
	}
	var deleteOpts client.DeleteOptions
	for _, opt := range opts {
		opt.ApplyToDelete(&deleteOpts)
	}
	c.deleteCalls++
	c.deletePropagation = deleteOpts.PropagationPolicy

	var live appsv1.StatefulSet
	if err := c.Client.Get(ctx, client.ObjectKeyFromObject(sts), &live); err != nil {
		return err
	}
	if !live.DeletionTimestamp.IsZero() {
		return nil
	}
	if c.lagAfterDelete {
		c.staleSts = live.DeepCopy()
	}
	// Add the orphan finalizer before Delete so the fake client sets DeletionTimestamp
	// and bumps ResourceVersion instead of immediately deleting the object.
	controllerutil.AddFinalizer(&live, metav1.FinalizerOrphanDependents)
	if err := c.Client.Update(ctx, &live); err != nil {
		return err
	}
	return c.Client.Delete(ctx, &live)
}

// finishOrphanDeletion simulates the garbage collector completing the orphan deletion of a terminating StatefulSet.
func finishOrphanDeletion(ctx context.Context, t *testing.T, c client.Client, key client.ObjectKey) {
	t.Helper()
	var sts appsv1.StatefulSet
	require.NoError(t, c.Get(ctx, key, &sts))
	require.False(t, sts.DeletionTimestamp.IsZero(), "StatefulSet must be terminating")
	sts.Finalizers = nil
	require.NoError(t, c.Update(ctx, &sts))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, key, &sts)), "StatefulSet must be deleted")
}

func requireStatefulSetSize(ctx context.Context, t *testing.T, c client.Client, key client.ObjectKey, size string) {
	t.Helper()
	var sts appsv1.StatefulSet
	require.NoError(t, c.Get(ctx, key, &sts))
	stsSize := stsobj.GetStorageSize(&sts, builder.DoltDataVolume)
	require.NotNil(t, stsSize)
	assert.Equal(t, 0, stsSize.Cmp(resource.MustParse(size)), "StatefulSet size: got %s, want %s", stsSize, size)
}

func requirePVCSize(ctx context.Context, t *testing.T, c client.Client, key client.ObjectKey, size string) {
	t.Helper()
	var pvc corev1.PersistentVolumeClaim
	require.NoError(t, c.Get(ctx, key, &pvc))
	pvcSize := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	assert.Equal(t, 0, pvcSize.Cmp(resource.MustParse(size)), "PVC size: got %s, want %s", pvcSize.String(), size)
}

func markStatefulSetReady(ctx context.Context, t *testing.T, c client.Client, key client.ObjectKey, replicas int32) {
	t.Helper()
	var sts appsv1.StatefulSet
	require.NoError(t, c.Get(ctx, key, &sts))
	sts.Status.Replicas = replicas
	sts.Status.ReadyReplicas = replicas
	require.NoError(t, c.Status().Update(ctx, &sts))
}

func TestReconcile_ResizeCompletesWithOrphanDeleteAndCacheLag(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)

	doltdb := newTestDoltDB("10Gi")
	existingSts := newTestStatefulSet(doltdb, "5Gi", 1)
	existingPVC := newTestPVC(doltdb, "5Gi")
	stsKey := client.ObjectKeyFromObject(existingSts)
	pvcKey := client.ObjectKeyFromObject(existingPVC)

	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&doltv1alpha.DoltDB{}, &appsv1.StatefulSet{}).
		WithObjects(doltdb, existingSts, existingPVC).
		Build()
	wrappedClient := &orphanDeleteClient{Client: baseClient, lagAfterDelete: true}

	stsReconciler := statefulset.NewReconciler(wrappedClient, nil, builder.NewBuilder(scheme))
	r := NewReconciler(wrappedClient, stsReconciler)

	// Reconcile 1: resizes PVC, orphan-deletes the 5Gi StatefulSet, and enters WaitStorageResize.
	res, err := r.Reconcile(ctx, doltdb)
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, res.RequeueAfter)
	assert.Equal(t, 1, wrappedClient.deleteCalls)
	require.NotNil(t, wrappedClient.deletePropagation)
	assert.Equal(t, metav1.DeletePropagationOrphan, *wrappedClient.deletePropagation)
	assert.True(t, doltdb.IsWaitingForStorageResize())
	assert.False(t, meta.IsStatusConditionTrue(doltdb.Status.Conditions, doltv1alpha.ConditionTypeStorageResized))
	requirePVCSize(ctx, t, baseClient, pvcKey, "10Gi")

	// Reconcile 2: the cache still returns the pre-delete 5Gi StatefulSet with ReadyReplicas=1. Re-running the
	// resize against it must be harmless, and must not mark StorageResized=True prematurely.
	res, err = r.Reconcile(ctx, doltdb)
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, res.RequeueAfter)
	assert.True(t, doltdb.IsWaitingForStorageResize())
	requirePVCSize(ctx, t, baseClient, pvcKey, "10Gi")

	// Reconcile 3: cache catches up and now sees the terminating 5Gi StatefulSet. Must keep waiting.
	wrappedClient.staleSts = nil
	res, err = r.Reconcile(ctx, doltdb)
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, res.RequeueAfter)
	assert.True(t, doltdb.IsWaitingForStorageResize())

	// Reconcile 4: old StatefulSet is gone; waitForStorageResize recreates it with 10Gi and requeues.
	finishOrphanDeletion(ctx, t, baseClient, stsKey)
	res, err = r.Reconcile(ctx, doltdb)
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, res.RequeueAfter)
	assert.True(t, doltdb.IsWaitingForStorageResize())
	requireStatefulSetSize(ctx, t, baseClient, stsKey, "10Gi")

	// Reconcile 5: the cache has not observed the recreated StatefulSet yet, so recreating it again fails with
	// AlreadyExists. Must requeue rather than fail the phase.
	wrappedClient.hideSts = true
	res, err = r.Reconcile(ctx, doltdb)
	require.NoError(t, err)
	assert.False(t, res.IsZero())
	assert.True(t, doltdb.IsWaitingForStorageResize())
	wrappedClient.hideSts = false

	// Reconcile 6: recreated StatefulSet becomes ready; storage resize completes.
	markStatefulSetReady(ctx, t, baseClient, stsKey, 1)
	res, err = r.Reconcile(ctx, doltdb)
	require.NoError(t, err)
	assert.True(t, res.IsZero())
	assert.True(t, meta.IsStatusConditionTrue(doltdb.Status.Conditions, doltv1alpha.ConditionTypeStorageResized))
	assert.False(t, doltdb.IsResizingStorage())
}

func TestReconcile_RestartsResizeWhenStatefulSetIsSmallerThanDesired(t *testing.T) {
	tests := []struct {
		name         string
		setCondition func(conditions.Conditioner)
	}{
		{
			// spec.storage.size grew again after the StatefulSet was recreated for an earlier resize.
			name:         "size grew while waiting for resize",
			setCondition: conditions.SetReadyWaitingStorageResize,
		},
		{
			// The resize was interrupted after StorageResized=False was set but before the StatefulSet was deleted.
			name:         "resize interrupted before StatefulSet deletion",
			setCondition: conditions.SetReadyStorageResizing,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := newTestScheme(t)

			doltdb := newTestDoltDB("20Gi")
			tt.setCondition(&doltdb.Status)
			existingSts := newTestStatefulSet(doltdb, "10Gi", 1)
			existingPVC := newTestPVC(doltdb, "10Gi")
			stsKey := client.ObjectKeyFromObject(existingSts)
			pvcKey := client.ObjectKeyFromObject(existingPVC)

			baseClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&doltv1alpha.DoltDB{}, &appsv1.StatefulSet{}).
				WithObjects(doltdb, existingSts, existingPVC).
				Build()
			wrappedClient := &orphanDeleteClient{Client: baseClient}
			stsReconciler := statefulset.NewReconciler(wrappedClient, nil, builder.NewBuilder(scheme))
			r := NewReconciler(wrappedClient, stsReconciler)

			// The live 10Gi StatefulSet must be replaced rather than waited on forever.
			res, err := r.Reconcile(ctx, doltdb)
			require.NoError(t, err)
			assert.Equal(t, 1*time.Second, res.RequeueAfter)
			assert.Equal(t, 1, wrappedClient.deleteCalls)
			require.NotNil(t, wrappedClient.deletePropagation)
			assert.Equal(t, metav1.DeletePropagationOrphan, *wrappedClient.deletePropagation)
			assert.True(t, doltdb.IsWaitingForStorageResize())
			requirePVCSize(ctx, t, baseClient, pvcKey, "20Gi")

			finishOrphanDeletion(ctx, t, baseClient, stsKey)
			res, err = r.Reconcile(ctx, doltdb)
			require.NoError(t, err)
			assert.Equal(t, 1*time.Second, res.RequeueAfter)
			requireStatefulSetSize(ctx, t, baseClient, stsKey, "20Gi")

			markStatefulSetReady(ctx, t, baseClient, stsKey, 1)
			res, err = r.Reconcile(ctx, doltdb)
			require.NoError(t, err)
			assert.True(t, res.IsZero())
			assert.True(t, meta.IsStatusConditionTrue(doltdb.Status.Conditions, doltv1alpha.ConditionTypeStorageResized))
		})
	}
}

func TestReconcile_RecreatesWithLatestSizeWhenSizeGrowsDuringDeletion(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)

	doltdb := newTestDoltDB("10Gi")
	existingSts := newTestStatefulSet(doltdb, "5Gi", 1)
	existingPVC := newTestPVC(doltdb, "5Gi")
	stsKey := client.ObjectKeyFromObject(existingSts)
	pvcKey := client.ObjectKeyFromObject(existingPVC)

	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&doltv1alpha.DoltDB{}, &appsv1.StatefulSet{}).
		WithObjects(doltdb, existingSts, existingPVC).
		Build()
	wrappedClient := &orphanDeleteClient{Client: baseClient}
	stsReconciler := statefulset.NewReconciler(wrappedClient, nil, builder.NewBuilder(scheme))
	r := NewReconciler(wrappedClient, stsReconciler)

	res, err := r.Reconcile(ctx, doltdb)
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, res.RequeueAfter)
	assert.True(t, doltdb.IsWaitingForStorageResize())
	requirePVCSize(ctx, t, baseClient, pvcKey, "10Gi")

	// spec.storage.size grows while the old StatefulSet is still terminating.
	doltdb.Spec.Storage.Size = ptr.To(resource.MustParse("20Gi"))
	require.NoError(t, baseClient.Update(ctx, doltdb))
	finishOrphanDeletion(ctx, t, baseClient, stsKey)

	// The StatefulSet is recreated from the latest spec, so the PVCs must be grown to match it.
	res, err = r.Reconcile(ctx, doltdb)
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, res.RequeueAfter)
	assert.True(t, doltdb.IsWaitingForStorageResize())
	requireStatefulSetSize(ctx, t, baseClient, stsKey, "20Gi")
	requirePVCSize(ctx, t, baseClient, pvcKey, "20Gi")
}

func TestReconcile_OrphanDeletesStatefulSetAlreadyBeingDeleted(t *testing.T) {
	tests := []struct {
		name            string
		finalizer       string
		wantDeleteCalls int
	}{
		{
			name:            "foreground deletion is re-issued as orphan",
			finalizer:       metav1.FinalizerDeleteDependents,
			wantDeleteCalls: 1,
		},
		{
			name:            "orphan deletion is not re-issued",
			finalizer:       metav1.FinalizerOrphanDependents,
			wantDeleteCalls: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := newTestScheme(t)

			doltdb := newTestDoltDB("10Gi")
			existingSts := newTestStatefulSet(doltdb, "5Gi", 1)
			existingSts.DeletionTimestamp = ptr.To(metav1.Now())
			existingSts.Finalizers = []string{tt.finalizer}
			existingPVC := newTestPVC(doltdb, "5Gi")

			baseClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&doltv1alpha.DoltDB{}, &appsv1.StatefulSet{}).
				WithObjects(doltdb, existingSts, existingPVC).
				Build()
			wrappedClient := &orphanDeleteClient{Client: baseClient}
			stsReconciler := statefulset.NewReconciler(wrappedClient, nil, builder.NewBuilder(scheme))
			r := NewReconciler(wrappedClient, stsReconciler)

			res, err := r.Reconcile(ctx, doltdb)
			require.NoError(t, err)
			assert.Equal(t, 1*time.Second, res.RequeueAfter)
			assert.Equal(t, tt.wantDeleteCalls, wrappedClient.deleteCalls)
			if tt.wantDeleteCalls > 0 {
				require.NotNil(t, wrappedClient.deletePropagation)
				assert.Equal(t, metav1.DeletePropagationOrphan, *wrappedClient.deletePropagation)
			}
			assert.True(t, doltdb.IsWaitingForStorageResize())
			requirePVCSize(ctx, t, baseClient, client.ObjectKeyFromObject(existingPVC), "10Gi")
		})
	}
}

func TestReconcile_RecoversFromInterruptedResizingCondition(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)

	doltdb := newTestDoltDB("10Gi")
	conditions.SetReadyStorageResizing(&doltdb.Status)
	resizedSts := newTestStatefulSet(doltdb, "10Gi", 1)
	resizedPVC := newTestPVC(doltdb, "10Gi")

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&doltv1alpha.DoltDB{}).
		WithObjects(doltdb, resizedSts, resizedPVC).
		Build()
	stsReconciler := statefulset.NewReconciler(fakeClient, nil, builder.NewBuilder(scheme))
	r := NewReconciler(fakeClient, stsReconciler)

	res, err := r.Reconcile(ctx, doltdb)
	require.NoError(t, err)
	assert.True(t, res.IsZero())
	assert.True(t, meta.IsStatusConditionTrue(doltdb.Status.Conditions, doltv1alpha.ConditionTypeStorageResized))
	assert.False(t, doltdb.IsResizingStorage())
}

func TestReconcile_WaitsForPVCResizeBeforeCompleting(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)

	doltdb := newTestDoltDB("10Gi")
	conditions.SetReadyWaitingStorageResize(&doltdb.Status)
	resizedSts := newTestStatefulSet(doltdb, "10Gi", 1)
	resizingPVC := newTestPVC(doltdb, "10Gi")
	resizingPVC.Status.Conditions = []corev1.PersistentVolumeClaimCondition{
		{
			Type:   corev1.PersistentVolumeClaimFileSystemResizePending,
			Status: corev1.ConditionTrue,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&doltv1alpha.DoltDB{}, &corev1.PersistentVolumeClaim{}).
		WithObjects(doltdb, resizedSts, resizingPVC).
		Build()
	stsReconciler := statefulset.NewReconciler(fakeClient, nil, builder.NewBuilder(scheme))
	r := NewReconciler(fakeClient, stsReconciler)

	res, err := r.Reconcile(ctx, doltdb)
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, res.RequeueAfter)
	assert.True(t, doltdb.IsWaitingForStorageResize())

	resizingPVC.Status.Conditions = nil
	require.NoError(t, fakeClient.Status().Update(ctx, resizingPVC))

	res, err = r.Reconcile(ctx, doltdb)
	require.NoError(t, err)
	assert.True(t, res.IsZero())
	assert.True(t, meta.IsStatusConditionTrue(doltdb.Status.Conditions, doltv1alpha.ConditionTypeStorageResized))
}

func TestReconcile_RejectsStorageShrink(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)

	doltdb := newTestDoltDB("5Gi")
	existingSts := newTestStatefulSet(doltdb, "10Gi", 1)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&doltv1alpha.DoltDB{}).
		WithObjects(doltdb, existingSts).
		Build()
	stsReconciler := statefulset.NewReconciler(fakeClient, nil, builder.NewBuilder(scheme))
	r := NewReconciler(fakeClient, stsReconciler)

	_, err := r.Reconcile(ctx, doltdb)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot decrease storage size")
}
