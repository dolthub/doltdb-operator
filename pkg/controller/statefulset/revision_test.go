// Copyright (c) 2025 Electronic Arts Inc. All rights reserved.

package statefulset

import (
	"context"
	"testing"

	doltv1alpha "github.com/electronicarts/doltdb-operator/api/v1alpha"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestCurrentUpdateRevision(t *testing.T) {
	tests := []struct {
		name    string
		sts     *appsv1.StatefulSet
		wantRev string
		wantOK  bool
	}{
		{
			name:   "nil StatefulSet",
			sts:    nil,
			wantOK: false,
		},
		{
			name: "observedGeneration lags behind generation",
			sts: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status: appsv1.StatefulSetStatus{
					ObservedGeneration: 1,
					UpdateRevision:     "rev-1",
				},
			},
			wantOK: false,
		},
		{
			name: "updateRevision unset at current generation",
			sts: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 1},
				Status: appsv1.StatefulSetStatus{
					ObservedGeneration: 1,
					UpdateRevision:     "",
				},
			},
			wantOK: false,
		},
		{
			name: "observedGeneration matches generation with updateRevision set",
			sts: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status: appsv1.StatefulSetStatus{
					ObservedGeneration: 2,
					UpdateRevision:     "rev-2",
				},
			},
			wantRev: "rev-2",
			wantOK:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rev, ok := CurrentUpdateRevision(tt.sts)
			assert.Equal(t, tt.wantRev, rev)
			assert.Equal(t, tt.wantOK, ok)
		})
	}
}

func TestGetRevision_ObservedGenerationGuard(t *testing.T) {
	scheme := newTestScheme(t)
	doltdb := &doltv1alpha.DoltDB{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-doltdb",
			Namespace: "default",
		},
	}

	t.Run("returns empty string when observedGeneration lags behind generation", func(t *testing.T) {
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "my-doltdb",
				Namespace:  "default",
				Generation: 2,
			},
			Status: appsv1.StatefulSetStatus{
				ObservedGeneration: 1,
				UpdateRevision:     "rev-1",
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sts).Build()

		rev, err := GetRevision(context.Background(), fakeClient, doltdb)
		require.NoError(t, err)
		assert.Empty(t, rev)
	})

	t.Run("returns updateRevision when observedGeneration matches generation", func(t *testing.T) {
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "my-doltdb",
				Namespace:  "default",
				Generation: 2,
			},
			Status: appsv1.StatefulSetStatus{
				ObservedGeneration: 2,
				UpdateRevision:     "rev-2",
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sts).Build()

		rev, err := GetRevision(context.Background(), fakeClient, doltdb)
		require.NoError(t, err)
		assert.Equal(t, "rev-2", rev)
	})
}
