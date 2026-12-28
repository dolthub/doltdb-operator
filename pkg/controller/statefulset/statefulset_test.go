// Copyright (c) 2025 Electronic Arts Inc. All rights reserved.

package statefulset

import (
	"context"
	"errors"
	"testing"
	"time"

	doltv1alpha "github.com/electronicarts/doltdb-operator/api/v1alpha"
	"github.com/electronicarts/doltdb-operator/pkg/builder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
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

func drainRecorderEvents(recorder *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case evt := <-recorder.Events:
			events = append(events, evt)
		default:
			return events
		}
	}
}

func TestReconcileWithUpdates_OwnerReferenceAdoption(t *testing.T) {
	doltOwnerRef := metav1.OwnerReference{
		APIVersion:         "k8s.dolthub.com/v1alpha",
		Kind:               "DoltDB",
		Name:               "my-doltdb",
		UID:                types.UID("dolt-uid"),
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}
	staleSameNameControllerRef := metav1.OwnerReference{
		APIVersion:         "k8s.dolthub.com/v1alpha",
		Kind:               "DoltDB",
		Name:               "my-doltdb",
		UID:                types.UID("old-dolt-uid"),
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}
	nonControllerOtherRef := metav1.OwnerReference{
		APIVersion: "example.com/v1",
		Kind:       "ExternalOwner",
		Name:       "external-1",
		UID:        types.UID("external-uid"),
		Controller: ptr.To(false),
	}
	nonControllerSameRef := metav1.OwnerReference{
		APIVersion: "k8s.dolthub.com/v1alpha",
		Kind:       "DoltDB",
		Name:       "my-doltdb",
		UID:        types.UID("dolt-uid"),
		Controller: ptr.To(false),
	}
	differentControllerRef := metav1.OwnerReference{
		APIVersion:         "example.com/v1",
		Kind:               "OtherController",
		Name:               "other-ctrl",
		UID:                types.UID("other-ctrl-uid"),
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}

	now := metav1.NewTime(time.Now())

	tests := []struct {
		name               string
		deletionTimestamp  *metav1.Time
		existingOwnerRefs  []metav1.OwnerReference
		expectedOwnerRefs  []metav1.OwnerReference
		expectedController *types.UID
		wantEventContains  string
		wantNoEvents       bool
	}{
		{
			name:               "adopts unowned StatefulSet",
			existingOwnerRefs:  nil,
			expectedOwnerRefs:  []metav1.OwnerReference{doltOwnerRef},
			expectedController: ptr.To(doltOwnerRef.UID),
			wantEventContains:  "StatefulSetAdopted",
		},
		{
			name:               "preserves non-controller ownerReferences when adopting",
			existingOwnerRefs:  []metav1.OwnerReference{nonControllerOtherRef},
			expectedOwnerRefs:  []metav1.OwnerReference{nonControllerOtherRef, doltOwnerRef},
			expectedController: ptr.To(doltOwnerRef.UID),
			wantEventContains:  "StatefulSetAdopted",
		},
		{
			name:               "upgrades matching non-controller ownerReference in place without duplicating",
			existingOwnerRefs:  []metav1.OwnerReference{nonControllerSameRef, nonControllerOtherRef},
			expectedOwnerRefs:  []metav1.OwnerReference{doltOwnerRef, nonControllerOtherRef},
			expectedController: ptr.To(doltOwnerRef.UID),
			wantEventContains:  "StatefulSetAdopted",
		},
		{
			name:               "replaces stale same-name controller ownerReference UID in place",
			existingOwnerRefs:  []metav1.OwnerReference{staleSameNameControllerRef},
			expectedOwnerRefs:  []metav1.OwnerReference{doltOwnerRef},
			expectedController: ptr.To(doltOwnerRef.UID),
			wantEventContains:  "StatefulSetAdopted",
		},
		{
			name:               "keeps existing matching controller ownerReference unchanged",
			existingOwnerRefs:  []metav1.OwnerReference{doltOwnerRef},
			expectedOwnerRefs:  []metav1.OwnerReference{doltOwnerRef},
			expectedController: ptr.To(doltOwnerRef.UID),
			wantNoEvents:       true,
		},
		{
			name:               "does not replace existing different controller ownerReference and emits warning event",
			existingOwnerRefs:  []metav1.OwnerReference{differentControllerRef},
			expectedOwnerRefs:  []metav1.OwnerReference{differentControllerRef},
			expectedController: ptr.To(differentControllerRef.UID),
			wantEventContains:  "StatefulSetAlreadyOwned",
		},
		{
			name:               "skips adoption while DoltDB is terminating (orphan-cascade delete)",
			deletionTimestamp:  &now,
			existingOwnerRefs:  nil,
			expectedOwnerRefs:  nil,
			expectedController: nil,
			wantNoEvents:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := newTestScheme(t)
			doltdb := &doltv1alpha.DoltDB{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "my-doltdb",
					Namespace:         "default",
					UID:               doltOwnerRef.UID,
					DeletionTimestamp: tt.deletionTimestamp,
				},
			}
			existingSts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "my-doltdb",
					Namespace:       "default",
					OwnerReferences: tt.existingOwnerRefs,
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To(int32(1)),
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "dolt", Image: "dolthub/dolt-sql-server:1.40.0"}},
						},
					},
				},
			}

			desiredSts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-doltdb",
					Namespace: "default",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: ptr.To(int32(3)),
					UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
						Type: appsv1.OnDeleteStatefulSetStrategyType,
					},
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "dolt", Image: "dolthub/dolt-sql-server:1.41.0"}},
						},
					},
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(existingSts).
				Build()
			recorder := record.NewFakeRecorder(10)
			r := NewReconciler(fakeClient, nil, builder.NewBuilder(scheme), WithEventRecorder(recorder))

			err := r.ReconcileWithUpdates(context.Background(), doltdb, desiredSts)
			require.NoError(t, err)

			var updated appsv1.StatefulSet
			require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(existingSts), &updated))

			assert.Equal(t, tt.expectedOwnerRefs, updated.OwnerReferences)
			controllerRef := metav1.GetControllerOf(&updated)
			if tt.expectedController == nil {
				assert.Nil(t, controllerRef)
			} else {
				require.NotNil(t, controllerRef)
				assert.Equal(t, *tt.expectedController, controllerRef.UID)
			}

			// Spec fields are always patched.
			assert.Equal(t, ptr.To(int32(3)), updated.Spec.Replicas)
			assert.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, updated.Spec.UpdateStrategy.Type)
			assert.Equal(t, "dolthub/dolt-sql-server:1.41.0", updated.Spec.Template.Spec.Containers[0].Image)

			events := drainRecorderEvents(recorder)
			if tt.wantNoEvents {
				assert.Empty(t, events)
			} else if tt.wantEventContains != "" {
				require.Len(t, events, 1)
				assert.Contains(t, events[0], tt.wantEventContains)
			}
		})
	}
}

// concurrentOwnerClient simulates another actor adding an ownerReference on the server after the
// controller's cached Get and before its Patch.
type concurrentOwnerClient struct {
	client.Client
	concurrentOwner metav1.OwnerReference
	mutated         bool
}

func (c *concurrentOwnerClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if !c.mutated {
		c.mutated = true
		var live appsv1.StatefulSet
		if err := c.Client.Get(ctx, client.ObjectKeyFromObject(obj), &live); err != nil {
			return err
		}
		live.OwnerReferences = append(live.OwnerReferences, c.concurrentOwner)
		if err := c.Client.Update(ctx, &live); err != nil {
			return err
		}
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func TestReconcileWithUpdates_OptimisticLockPreventsOverwritingConcurrentOwnerRef(t *testing.T) {
	scheme := newTestScheme(t)
	doltdb := &doltv1alpha.DoltDB{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-doltdb",
			Namespace: "default",
			UID:       types.UID("dolt-uid"),
		},
	}
	existingSts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-doltdb",
			Namespace: "default",
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(int32(1)),
		},
	}
	desiredSts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-doltdb",
			Namespace: "default",
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(int32(3)),
		},
	}
	concurrentOwner := metav1.OwnerReference{
		APIVersion: "example.com/v1",
		Kind:       "ConcurrentController",
		Name:       "concurrent-ctrl",
		UID:        types.UID("concurrent-uid"),
		Controller: ptr.To(true),
	}

	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(existingSts).
		Build()
	wrapped := &concurrentOwnerClient{
		Client:          baseClient,
		concurrentOwner: concurrentOwner,
	}
	recorder := record.NewFakeRecorder(10)
	r := NewReconciler(wrapped, nil, builder.NewBuilder(scheme), WithEventRecorder(recorder))

	err := r.ReconcileWithUpdates(context.Background(), doltdb, desiredSts)
	require.Error(t, err)
	assert.True(t, apierrors.IsConflict(err), "expected optimistic lock conflict, got: %v", err)

	// Concurrently added ownerReference must remain intact on the server.
	var persisted appsv1.StatefulSet
	require.NoError(t, baseClient.Get(context.Background(), client.ObjectKeyFromObject(existingSts), &persisted))
	assert.Equal(t, []metav1.OwnerReference{concurrentOwner}, persisted.OwnerReferences)

	// No adoption event should be emitted when Patch fails.
	assert.Empty(t, drainRecorderEvents(recorder))
}

type failingPatchClient struct {
	client.Client
	patchErr error
}

func (c *failingPatchClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	return c.patchErr
}

func TestReconcileWithUpdates_DoesNotEmitAdoptionEventOnPatchFailure(t *testing.T) {
	scheme := newTestScheme(t)
	doltdb := &doltv1alpha.DoltDB{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-doltdb",
			Namespace: "default",
			UID:       types.UID("dolt-uid"),
		},
	}
	existingSts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-doltdb",
			Namespace: "default",
		},
	}
	desiredSts := existingSts.DeepCopy()

	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(existingSts).
		Build()
	wrapped := &failingPatchClient{
		Client:   baseClient,
		patchErr: apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "statefulsets"}, "my-doltdb", errors.New("denied")),
	}
	recorder := record.NewFakeRecorder(10)
	r := NewReconciler(wrapped, nil, builder.NewBuilder(scheme), WithEventRecorder(recorder))

	err := r.ReconcileWithUpdates(context.Background(), doltdb, desiredSts)
	require.Error(t, err)
	assert.Empty(t, drainRecorderEvents(recorder))
}

func TestReconcile_SkipsTerminatingDoltDB(t *testing.T) {
	scheme := newTestScheme(t)
	now := metav1.NewTime(time.Now())
	doltdb := &doltv1alpha.DoltDB{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "my-doltdb",
			Namespace:         "default",
			UID:               types.UID("dolt-uid"),
			DeletionTimestamp: &now,
			Finalizers:        []string{"orphan"},
		},
		Spec: doltv1alpha.DoltDBSpec{
			EngineVersion:  "1.41.0",
			Replicas:       3,
			UpdateStrategy: doltv1alpha.ReplicasFirstPrimaryLastUpdateType,
		},
	}
	existingSts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-doltdb",
			Namespace: "default",
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(int32(1)),
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(doltdb, existingSts).
		Build()
	recorder := record.NewFakeRecorder(10)
	r := NewReconciler(fakeClient, nil, builder.NewBuilder(scheme), WithEventRecorder(recorder))

	result, err := r.Reconcile(context.Background(), doltdb)
	require.NoError(t, err)
	assert.True(t, result.IsZero())

	var persisted appsv1.StatefulSet
	require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(existingSts), &persisted))
	assert.Empty(t, persisted.OwnerReferences, "terminating DoltDB must not adopt orphaned StatefulSet")
	assert.Equal(t, ptr.To(int32(1)), persisted.Spec.Replicas)
	assert.Empty(t, drainRecorderEvents(recorder))
}

// generationBumpingClient simulates a real Kubernetes API server paired with a lagging informer cache:
// Patch bumps metadata.generation on the returned object in memory (leaving status.observedGeneration
// behind), while subsequent Get calls continue returning the pre-patch generation.
type generationBumpingClient struct {
	client.Client
	staleSts *appsv1.StatefulSet
}

func (c *generationBumpingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if sts, ok := obj.(*appsv1.StatefulSet); ok && c.staleSts != nil && key == client.ObjectKeyFromObject(c.staleSts) {
		c.staleSts.DeepCopyInto(sts)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *generationBumpingClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if err := c.Client.Patch(ctx, obj, patch, opts...); err != nil {
		return err
	}
	if sts, ok := obj.(*appsv1.StatefulSet); ok {
		sts.Generation++
	}
	return nil
}

func TestReconcile_AdoptsOrphanAndRequeuesWhenPatchBumpsGenerationWithStaleCache(t *testing.T) {
	scheme := newTestScheme(t)
	doltdb := &doltv1alpha.DoltDB{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-doltdb",
			Namespace: "default",
			UID:       types.UID("dolt-uid"),
		},
		Spec: doltv1alpha.DoltDBSpec{
			EngineVersion:  "1.41.0",
			Replicas:       1,
			UpdateStrategy: doltv1alpha.ReplicasFirstPrimaryLastUpdateType,
		},
		Status: doltv1alpha.DoltDBStatus{
			CurrentPrimary:         ptr.To("my-doltdb-0"),
			CurrentPrimaryPodIndex: ptr.To(0),
		},
	}

	existingSts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "my-doltdb",
			Namespace:  "default",
			Generation: 1,
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(int32(1)),
		},
		Status: appsv1.StatefulSetStatus{
			ObservedGeneration: 1,
			UpdateRevision:     "rev-1",
			ReadyReplicas:      1,
		},
	}

	podLabels := builder.NewLabelsBuilder().
		WithDoltSelectorLabels(doltdb).
		WithLabels(map[string]string{"controller-revision-hash": "rev-1"}).
		Build()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-doltdb-0",
			Namespace: "default",
			Labels:    podLabels,
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(doltdb, existingSts, pod).
		Build()
	var liveSts appsv1.StatefulSet
	require.NoError(t, baseClient.Get(context.Background(), client.ObjectKeyFromObject(existingSts), &liveSts))

	wrappedClient := &generationBumpingClient{
		Client:   baseClient,
		staleSts: liveSts.DeepCopy(),
	}

	r := NewReconciler(wrappedClient, nil, builder.NewBuilder(scheme))
	result, err := r.Reconcile(context.Background(), doltdb)
	assert.ErrorIs(t, err, ErrSkipReconciliationPhase, "must allow later DoltDB phases to continue running")
	assert.Equal(t, 1*time.Second, result.RequeueAfter, "must requeue when patched generation outpaces status.observedGeneration")

	var persisted appsv1.StatefulSet
	require.NoError(t, baseClient.Get(context.Background(), client.ObjectKeyFromObject(existingSts), &persisted))
	controllerRef := metav1.GetControllerOf(&persisted)
	require.NotNil(t, controllerRef, "orphaned StatefulSet must be adopted with a controller ownerReference")
	assert.Equal(t, doltdb.UID, controllerRef.UID)
}

// notFoundStatefulSetClient simulates an informer cache that has not yet observed a StatefulSet that exists in the
// API server, e.g. one created by the previous reconcile.
type notFoundStatefulSetClient struct {
	client.Client
}

func (c *notFoundStatefulSetClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*appsv1.StatefulSet); ok {
		return apierrors.NewNotFound(appsv1.Resource("statefulsets"), key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestReconcile_RequeuesWhenCreateFailsWithAlreadyExists(t *testing.T) {
	scheme := newTestScheme(t)
	doltdb := &doltv1alpha.DoltDB{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-doltdb",
			Namespace: "default",
			UID:       types.UID("dolt-uid"),
		},
		Spec: doltv1alpha.DoltDBSpec{
			EngineVersion:  "1.41.0",
			Replicas:       1,
			UpdateStrategy: doltv1alpha.ReplicasFirstPrimaryLastUpdateType,
		},
	}
	existingSts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-doltdb",
			Namespace: "default",
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(int32(1)),
		},
	}

	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(doltdb, existingSts).
		Build()
	r := NewReconciler(&notFoundStatefulSetClient{Client: baseClient}, nil, builder.NewBuilder(scheme))

	result, err := r.Reconcile(context.Background(), doltdb)
	require.NoError(t, err, "AlreadyExists from a stale cache must not fail the phase")
	assert.False(t, result.IsZero(), "must requeue so the next reconcile sees the existing StatefulSet")
}
