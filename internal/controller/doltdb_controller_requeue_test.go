// Copyright (c) 2025 Electronic Arts Inc. All rights reserved.

package controller

import (
	"context"
	"testing"
	"time"

	doltv1alpha "github.com/electronicarts/doltdb-operator/api/v1alpha"
	stsctrl "github.com/electronicarts/doltdb-operator/pkg/controller/statefulset"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctrl "sigs.k8s.io/controller-runtime"
)

func TestMergeRequeueResult(t *testing.T) {
	tests := []struct {
		name string
		a    ctrl.Result
		b    ctrl.Result
		want ctrl.Result
	}{
		{
			name: "both zero",
			a:    ctrl.Result{},
			b:    ctrl.Result{},
			want: ctrl.Result{},
		},
		{
			name: "first zero returns second",
			a:    ctrl.Result{},
			b:    ctrl.Result{RequeueAfter: 1 * time.Second},
			want: ctrl.Result{RequeueAfter: 1 * time.Second},
		},
		{
			name: "second zero returns first",
			a:    ctrl.Result{RequeueAfter: 1 * time.Second},
			b:    ctrl.Result{},
			want: ctrl.Result{RequeueAfter: 1 * time.Second},
		},
		{
			name: "chooses shorter RequeueAfter",
			a:    ctrl.Result{RequeueAfter: 1 * time.Second},
			b:    ctrl.Result{RequeueAfter: 5 * time.Second},
			want: ctrl.Result{RequeueAfter: 1 * time.Second},
		},
		{
			name: "immediate requeue overrides RequeueAfter",
			a:    ctrl.Result{RequeueAfter: 1 * time.Second},
			b:    ctrl.Result{Requeue: true},
			want: ctrl.Result{Requeue: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, mergeRequeueResult(tt.a, tt.b))
		})
	}
}

func TestRunPhases_ContinuesAfterDeferredRequeue(t *testing.T) {
	r := &DoltDBReconciler{}
	doltdb := &doltv1alpha.DoltDB{}

	t.Run("ErrSkipReconciliationPhase with RequeueAfter runs later phases and preserves requeue", func(t *testing.T) {
		var ran []string
		phases := []reconcilePhaseDoltDB{
			{
				Name: "StatefulSet",
				Reconcile: func(context.Context, *doltv1alpha.DoltDB) (ctrl.Result, error) {
					ran = append(ran, "StatefulSet")
					return ctrl.Result{RequeueAfter: 1 * time.Second}, stsctrl.ErrSkipReconciliationPhase
				},
			},
			{
				Name: "Service",
				Reconcile: func(context.Context, *doltv1alpha.DoltDB) (ctrl.Result, error) {
					ran = append(ran, "Service")
					return ctrl.Result{}, nil
				},
			},
			{
				Name: "Replication",
				Reconcile: func(context.Context, *doltv1alpha.DoltDB) (ctrl.Result, error) {
					ran = append(ran, "Replication")
					return ctrl.Result{}, nil
				},
			},
		}

		result, err := r.runPhases(context.Background(), doltdb, phases)
		require.NoError(t, err)
		assert.Equal(t, []string{"StatefulSet", "Service", "Replication"}, ran)
		assert.Equal(t, ctrl.Result{RequeueAfter: 1 * time.Second}, result)
	})

	t.Run("blocking requeue still stops before subsequent phases", func(t *testing.T) {
		var ran []string
		phases := []reconcilePhaseDoltDB{
			{
				Name: "PreScaleDown",
				Reconcile: func(context.Context, *doltv1alpha.DoltDB) (ctrl.Result, error) {
					ran = append(ran, "PreScaleDown")
					return ctrl.Result{Requeue: true}, nil
				},
			},
			{
				Name: "StatefulSet",
				Reconcile: func(context.Context, *doltv1alpha.DoltDB) (ctrl.Result, error) {
					ran = append(ran, "StatefulSet")
					return ctrl.Result{}, nil
				},
			},
		}

		result, err := r.runPhases(context.Background(), doltdb, phases)
		require.NoError(t, err)
		assert.Equal(t, []string{"PreScaleDown"}, ran)
		assert.Equal(t, ctrl.Result{Requeue: true}, result)
	})
}
