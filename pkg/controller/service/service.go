// Copyright (c) 2025 Electronic Arts Inc. All rights reserved.

package service

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// portKey is used to uniquely identify a Service port by its port number and protocol.
type portKey struct {
	port     int32
	protocol corev1.Protocol
}

type Reconciler struct {
	client.Client
}

// NewReconciler creates a new ServiceReconciler with the given client.
func NewReconciler(client client.Client) *Reconciler {
	return &Reconciler{
		Client: client,
	}
}

// Reconcile creates the Service if it does not exist. Otherwise, it patches the fields managed by this
// reconciler using the desired Service, preserving cluster-assigned NodePorts where appropriate.
func (r *Reconciler) Reconcile(ctx context.Context, desiredSvc *corev1.Service) error {
	key := client.ObjectKeyFromObject(desiredSvc)
	var existingSvc corev1.Service
	if err := r.Get(ctx, key, &existingSvc); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("error getting Service: %v", err)
		}
		if err := r.Create(ctx, desiredSvc); err != nil {
			return fmt.Errorf("error creating Service: %v", err)
		}
		return nil
	}

	patch := client.MergeFrom(existingSvc.DeepCopy())
	updateServicePorts(&existingSvc, desiredSvc)
	updateAllocateLoadBalancerNodePorts(&existingSvc, desiredSvc)
	existingSvc.Spec.Selector = desiredSvc.Spec.Selector
	existingSvc.Spec.Type = desiredSvc.Spec.Type

	if existingSvc.Annotations == nil {
		existingSvc.Annotations = make(map[string]string)
	}
	for k, v := range desiredSvc.Annotations {
		existingSvc.Annotations[k] = v
	}
	if existingSvc.Labels == nil {
		existingSvc.Labels = make(map[string]string)
	}
	for k, v := range desiredSvc.Labels {
		existingSvc.Labels[k] = v
	}

	return r.Patch(ctx, &existingSvc, patch)
}

// updateServicePorts replaces the existing Service ports with the desired ports. For NodePort and
// LoadBalancer Services, it preserves an existing NodePort for a matching port when the desired port
// does not specify one. For other Service types, it clears NodePort values.
func updateServicePorts(existingSvc, desiredSvc *corev1.Service) {
	if existingSvc == nil || desiredSvc == nil {
		return
	}

	existingPorts := make(map[portKey]int32, len(existingSvc.Spec.Ports))
	for _, port := range existingSvc.Spec.Ports {
		existingPorts[servicePortKey(port)] = port.NodePort
	}

	// NodePort is only valid when the Service type supports it.
	isNodePortSupported := desiredSvc.Spec.Type == corev1.ServiceTypeNodePort ||
		desiredSvc.Spec.Type == corev1.ServiceTypeLoadBalancer

	updatedPorts := make([]corev1.ServicePort, 0, len(desiredSvc.Spec.Ports))
	for _, desiredPort := range desiredSvc.Spec.Ports {
		if desiredPort.Protocol == "" {
			desiredPort.Protocol = corev1.ProtocolTCP
		}
		if desiredPort.TargetPort.IntVal == 0 && desiredPort.TargetPort.StrVal == "" {
			desiredPort.TargetPort = intstr.FromInt32(desiredPort.Port)
		}
		nodePort, portExists := existingPorts[servicePortKey(desiredPort)]

		if !isNodePortSupported {
			// Reset NodePort to 0 when the Service type does not support it to avoid Kubernetes validation errors.
			desiredPort.NodePort = 0
		} else if desiredPort.NodePort == 0 && portExists {
			// Preserve the existing auto-assigned NodePort when desiredPort does not specify one.
			desiredPort.NodePort = nodePort
		}
		// Otherwise, use the NodePort from desiredPort as-is.
		updatedPorts = append(updatedPorts, desiredPort)
	}

	existingSvc.Spec.Ports = updatedPorts
}

func servicePortKey(port corev1.ServicePort) portKey {
	proto := port.Protocol

	// Ensure the protocol is set to TCP if not specified.
	// see: https://kubernetes.io/docs/reference/kubernetes-api/core/service-v1/
	if proto == "" {
		proto = corev1.ProtocolTCP
	}

	return portKey{
		port:     port.Port,
		protocol: proto,
	}
}

// updateAllocateLoadBalancerNodePorts clears the setting for non-LoadBalancer Services, copies an explicitly
// configured value for LoadBalancer Services, and preserves the existing value when the desired value is nil.
func updateAllocateLoadBalancerNodePorts(existingSvc, desiredSvc *corev1.Service) {
	if existingSvc == nil || desiredSvc == nil {
		return
	}

	if desiredSvc.Spec.Type != corev1.ServiceTypeLoadBalancer {
		// Clear the allocation setting when the desired service is not a LoadBalancer.
		// Allocation setting is only relevant for LoadBalancer services.
		existingSvc.Spec.AllocateLoadBalancerNodePorts = nil
		return
	}

	// Update the allocation setting only if the desired service explicitly sets it and is not nil.
	if desiredSvc.Spec.AllocateLoadBalancerNodePorts != nil {
		value := *desiredSvc.Spec.AllocateLoadBalancerNodePorts
		existingSvc.Spec.AllocateLoadBalancerNodePorts = &value
	}
}
