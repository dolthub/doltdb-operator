// Copyright (c) 2025 Electronic Arts Inc. All rights reserved.

package statefulset

import (
	"github.com/electronicarts/doltdb-operator/pkg/builder"
	"github.com/electronicarts/doltdb-operator/pkg/refresolver"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Reconciler struct {
	client.Client
	refResolver *refresolver.RefResolver
	builder     *builder.Builder
	recorder    record.EventRecorder
}

// ReconcilerOption configures optional dependencies on Reconciler.
type ReconcilerOption func(*Reconciler)

// WithEventRecorder attaches a Kubernetes EventRecorder to the Reconciler.
func WithEventRecorder(recorder record.EventRecorder) ReconcilerOption {
	return func(r *Reconciler) {
		r.recorder = recorder
	}
}

// NewReconciler creates a new Reconciler with the given client.
func NewReconciler(
	client client.Client,
	refResolver *refresolver.RefResolver,
	builder *builder.Builder,
	opts ...ReconcilerOption,
) *Reconciler {
	r := &Reconciler{
		Client:      client,
		refResolver: refResolver,
		builder:     builder,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}
