// Copyright (c) 2025 Electronic Arts Inc. All rights reserved.

package statefulset

import (
	"context"
	"testing"
	"time"

	doltv1alpha "github.com/electronicarts/doltdb-operator/api/v1alpha"
	"github.com/electronicarts/doltdb-operator/pkg/builder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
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

func TestReconcileWithUpdates_OwnerReferenceAdoption(t *testing.T) {
	doltOwnerRef := metav1.OwnerReference{
		APIVersion:         "k8s.dolthub.com/v1alpha",
		Kind:               "DoltDB",
		Name:               "my-doltdb",
		UID:                types.UID("dolt-uid"),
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

	tests := []struct {
		name               string
		existingOwnerRefs  []metav1.OwnerReference
		desiredOwnerRefs   []metav1.OwnerReference
		expectedOwnerRefs  []metav1.OwnerReference
		expectedController *types.UID
	}{
		{
			name:               "adopts unowned StatefulSet",
			existingOwnerRefs:  nil,
			desiredOwnerRefs:   []metav1.OwnerReference{doltOwnerRef},
			expectedOwnerRefs:  []metav1.OwnerReference{doltOwnerRef},
			expectedController: ptr.To(doltOwnerRef.UID),
		},
		{
			name:               "preserves non-controller ownerReferences when adopting",
			existingOwnerRefs:  []metav1.OwnerReference{nonControllerOtherRef},
			desiredOwnerRefs:   []metav1.OwnerReference{doltOwnerRef},
			expectedOwnerRefs:  []metav1.OwnerReference{nonControllerOtherRef, doltOwnerRef},
			expectedController: ptr.To(doltOwnerRef.UID),
		},
		{
			name:               "upgrades matching non-controller ownerReference in place without duplicating UID",
			existingOwnerRefs:  []metav1.OwnerReference{nonControllerSameRef, nonControllerOtherRef},
			desiredOwnerRefs:   []metav1.OwnerReference{doltOwnerRef},
			expectedOwnerRefs:  []metav1.OwnerReference{doltOwnerRef, nonControllerOtherRef},
			expectedController: ptr.To(doltOwnerRef.UID),
		},
		{
			name:               "keeps existing matching controller ownerReference unchanged",
			existingOwnerRefs:  []metav1.OwnerReference{doltOwnerRef},
			desiredOwnerRefs:   []metav1.OwnerReference{doltOwnerRef},
			expectedOwnerRefs:  []metav1.OwnerReference{doltOwnerRef},
			expectedController: ptr.To(doltOwnerRef.UID),
		},
		{
			name:               "does not replace existing different controller ownerReference",
			existingOwnerRefs:  []metav1.OwnerReference{differentControllerRef},
			desiredOwnerRefs:   []metav1.OwnerReference{doltOwnerRef},
			expectedOwnerRefs:  []metav1.OwnerReference{differentControllerRef},
			expectedController: ptr.To(differentControllerRef.UID),
		},
		{
			name:               "leaves ownerReferences untouched when desired has no controller ref",
			existingOwnerRefs:  []metav1.OwnerReference{nonControllerOtherRef},
			desiredOwnerRefs:   nil,
			expectedOwnerRefs:  []metav1.OwnerReference{nonControllerOtherRef},
			expectedController: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := newTestScheme(t)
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
					Name:            "my-doltdb",
					Namespace:       "default",
					OwnerReferences: tt.desiredOwnerRefs,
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
			r := NewReconciler(fakeClient, nil, builder.NewBuilder(scheme))

			err := r.ReconcileWithUpdates(context.Background(), desiredSts)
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
		})
	}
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
	wrappedClient := &generationBumpingClient{
		Client:   baseClient,
		staleSts: existingSts.DeepCopy(),
	}

	r := NewReconciler(wrappedClient, nil, builder.NewBuilder(scheme))
	result, err := r.Reconcile(context.Background(), doltdb)
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, result.RequeueAfter, "must requeue when patched generation outpaces status.observedGeneration")

	var persisted appsv1.StatefulSet
	require.NoError(t, baseClient.Get(context.Background(), client.ObjectKeyFromObject(existingSts), &persisted))
	controllerRef := metav1.GetControllerOf(&persisted)
	require.NotNil(t, controllerRef, "orphaned StatefulSet must be adopted with a controller ownerReference")
	assert.Equal(t, doltdb.UID, controllerRef.UID)
}
