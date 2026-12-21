// Copyright (c) 2025 Electronic Arts Inc. All rights reserved.

package status

import (
	"context"
	"testing"

	doltv1alpha "github.com/electronicarts/doltdb-operator/api/v1alpha"
	"github.com/electronicarts/doltdb-operator/pkg/builder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestSetUpdatedCondition_ObservedGenerationLag(t *testing.T) {
	tests := []struct {
		name               string
		generation         int64
		observedGeneration int64
		updateRevision     string
		podRevision        string
		wantCondition      bool
		wantStatus         metav1.ConditionStatus
		wantReason         string
	}{
		{
			name:               "marks PendingUpdate when observedGeneration lags behind generation despite pods matching old revision",
			generation:         2,
			observedGeneration: 1,
			updateRevision:     "rev-1",
			podRevision:        "rev-1",
			wantCondition:      true,
			wantStatus:         metav1.ConditionFalse,
			wantReason:         doltv1alpha.ConditionReasonPendingUpdate,
		},
		{
			name:               "leaves Updated unset on initial creation when updateRevision is empty",
			generation:         1,
			observedGeneration: 0,
			updateRevision:     "",
			podRevision:        "",
			wantCondition:      false,
		},
		{
			name:               "marks Updated when observedGeneration matches generation and all pods match updateRevision",
			generation:         2,
			observedGeneration: 2,
			updateRevision:     "rev-2",
			podRevision:        "rev-2",
			wantCondition:      true,
			wantStatus:         metav1.ConditionTrue,
			wantReason:         doltv1alpha.ConditionReasonUpdated,
		},
		{
			name:               "marks PendingUpdate when observedGeneration matches generation and pods are stale",
			generation:         2,
			observedGeneration: 2,
			updateRevision:     "rev-2",
			podRevision:        "rev-1",
			wantCondition:      true,
			wantStatus:         metav1.ConditionFalse,
			wantReason:         doltv1alpha.ConditionReasonPendingUpdate,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, doltv1alpha.AddToScheme(scheme))

			doltdb := &doltv1alpha.DoltDB{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-doltdb",
					Namespace: "default",
				},
				Spec: doltv1alpha.DoltDBSpec{
					Replicas: 1,
				},
			}
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "my-doltdb",
					Namespace:  "default",
					Generation: tt.generation,
				},
				Status: appsv1.StatefulSetStatus{
					ObservedGeneration: tt.observedGeneration,
					UpdateRevision:     tt.updateRevision,
				},
			}
			podLabels := builder.NewLabelsBuilder().
				WithDoltSelectorLabels(doltdb).
				WithLabels(map[string]string{"controller-revision-hash": tt.podRevision}).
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

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(doltdb, sts, pod).
				Build()
			r := NewReconciler(fakeClient, nil)

			err := r.setUpdatedCondition(context.Background(), doltdb, sts)
			require.NoError(t, err)

			cond := meta.FindStatusCondition(doltdb.Status.Conditions, doltv1alpha.ConditionTypeUpdated)
			if !tt.wantCondition {
				assert.Nil(t, cond)
				return
			}
			require.NotNil(t, cond)
			assert.Equal(t, tt.wantStatus, cond.Status)
			assert.Equal(t, tt.wantReason, cond.Reason)
		})
	}
}
