// Copyright (c) 2025 Electronic Arts Inc. All rights reserved.

package statefulset

import (
	"context"

	doltv1alpha "github.com/electronicarts/doltdb-operator/api/v1alpha"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CurrentUpdateRevision returns the StatefulSet's status.updateRevision when the StatefulSet
// controller has observed the current metadata.generation. It returns ("", false) when sts is nil,
// status.observedGeneration lags behind metadata.generation, or status.updateRevision is unset.
func CurrentUpdateRevision(sts *appsv1.StatefulSet) (string, bool) {
	if sts == nil || sts.Status.ObservedGeneration < sts.Generation || sts.Status.UpdateRevision == "" {
		return "", false
	}
	return sts.Status.UpdateRevision, true
}

// GetRevision returns the StatefulSet's current updateRevision, or an empty string if the
// StatefulSet controller has not yet observed the latest generation or set status.updateRevision.
func GetRevision(ctx context.Context, r client.Client, doltdb *doltv1alpha.DoltDB) (string, error) {
	var sts appsv1.StatefulSet
	if err := r.Get(ctx, client.ObjectKeyFromObject(doltdb), &sts); err != nil {
		return "", err
	}
	rev, ok := CurrentUpdateRevision(&sts)
	if !ok {
		return "", nil
	}
	return rev, nil
}
