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
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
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

// orphanDeleteClient simulates real Kubernetes DeletePropagationOrphan behavior and informer cache lag:
// Delete marks the StatefulSet as terminating with an orphan finalizer (bumping ResourceVersion)
// rather than removing it immediately, and optionally serves a stale pre-delete StatefulSet on Get
// until released.
type orphanDeleteClient struct {
	client.Client
	staleSts          *appsv1.StatefulSet
	deletePropagation *metav1.DeletionPropagation
}

func (c *orphanDeleteClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if sts, ok := obj.(*appsv1.StatefulSet); ok && c.staleSts != nil && key == client.ObjectKeyFromObject(c.staleSts) {
		c.staleSts.DeepCopyInto(sts)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *orphanDeleteClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if sts, ok := obj.(*appsv1.StatefulSet); ok {
		var deleteOpts client.DeleteOptions
		for _, opt := range opts {
			opt.ApplyToDelete(&deleteOpts)
		}
		c.deletePropagation = deleteOpts.PropagationPolicy

		var live appsv1.StatefulSet
		if err := c.Client.Get(ctx, client.ObjectKeyFromObject(sts), &live); err != nil {
			return err
		}
		// Keep a stale pre-delete copy to simulate informer cache lag immediately after Delete.
		c.staleSts = live.DeepCopy()

		// Add the orphan finalizer before Delete so the fake client sets DeletionTimestamp
		// and bumps ResourceVersion instead of immediately deleting the object.
		live.Finalizers = append(live.Finalizers, metav1.FinalizerOrphanDependents)
		if err := c.Client.Update(ctx, &live); err != nil {
			return err
		}
		return c.Client.Delete(ctx, &live)
	}
	return c.Client.Delete(ctx, obj, opts...)
}

func TestReconcile_ResizeCompletesWithOrphanDeleteAndCacheLag(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)

	doltdb := newTestDoltDB("10Gi")
	existingSts := newTestStatefulSet(doltdb, "5Gi", 1)
	existingPVC := newTestPVC(doltdb, "5Gi")

	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&doltv1alpha.DoltDB{}, &appsv1.StatefulSet{}).
		WithObjects(doltdb, existingSts, existingPVC).
		Build()
	wrappedClient := &orphanDeleteClient{Client: baseClient}

	stsReconciler := statefulset.NewReconciler(wrappedClient, nil, builder.NewBuilder(scheme))
	r := NewReconciler(wrappedClient, stsReconciler)

	// Reconcile 1: resizes PVC, orphan-deletes the 5Gi StatefulSet, and enters WaitStorageResize.
	// Even though the cache still returns the pre-delete 5Gi StatefulSet with ReadyReplicas=1,
	// it must requeue rather than prematurely marking StorageResized=True or getting stuck in ResizingStorage.
	res, err := r.Reconcile(ctx, doltdb)
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, res.RequeueAfter)
	require.NotNil(t, wrappedClient.deletePropagation)
	assert.Equal(t, metav1.DeletePropagationOrphan, *wrappedClient.deletePropagation)
	assert.True(t, doltdb.IsWaitingForStorageResize())
	assert.False(t, meta.IsStatusConditionTrue(doltdb.Status.Conditions, doltv1alpha.ConditionTypeStorageResized))

	var resizedPVC corev1.PersistentVolumeClaim
	require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(existingPVC), &resizedPVC))
	pvcSize := resizedPVC.Spec.Resources.Requests[corev1.ResourceStorage]
	assert.Equal(t, 0, pvcSize.Cmp(resource.MustParse("10Gi")))

	// Reconcile 2: cache catches up and now sees the terminating 5Gi StatefulSet (DeletionTimestamp != nil).
	// Must keep waiting rather than marking StorageResized=True.
	wrappedClient.staleSts = nil
	res, err = r.Reconcile(ctx, doltdb)
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, res.RequeueAfter)
	assert.True(t, doltdb.IsWaitingForStorageResize())

	// Simulate Kubernetes orphan GC finishing deletion of the old StatefulSet.
	var terminatingSts appsv1.StatefulSet
	require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(existingSts), &terminatingSts))
	require.False(t, terminatingSts.DeletionTimestamp.IsZero())
	terminatingSts.Finalizers = nil
	require.NoError(t, baseClient.Update(ctx, &terminatingSts))

	// Reconcile 3: old StatefulSet is gone; waitForStorageResize recreates it with 10Gi and requeues.
	res, err = r.Reconcile(ctx, doltdb)
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, res.RequeueAfter)
	assert.True(t, doltdb.IsWaitingForStorageResize())

	var recreatedSts appsv1.StatefulSet
	require.NoError(t, baseClient.Get(ctx, client.ObjectKeyFromObject(existingSts), &recreatedSts))
	recreatedSize := stsobj.GetStorageSize(&recreatedSts, builder.DoltDataVolume)
	require.NotNil(t, recreatedSize)
	assert.Equal(t, 0, recreatedSize.Cmp(resource.MustParse("10Gi")))

	// Reconcile 4: recreated StatefulSet becomes ready; storage resize completes.
	recreatedSts.Status.Replicas = 1
	recreatedSts.Status.ReadyReplicas = 1
	require.NoError(t, baseClient.Status().Update(ctx, &recreatedSts))

	res, err = r.Reconcile(ctx, doltdb)
	require.NoError(t, err)
	assert.True(t, res.IsZero())
	assert.True(t, meta.IsStatusConditionTrue(doltdb.Status.Conditions, doltv1alpha.ConditionTypeStorageResized))
	assert.False(t, doltdb.IsResizingStorage())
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
