// Copyright (c) 2025 Electronic Arts Inc. All rights reserved.

package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestUpdateServicePortsDoesNotPatchDefaultedPorts(t *testing.T) {
	tests := []struct {
		name        string
		serviceType corev1.ServiceType
		existing    []corev1.ServicePort
		desired     []corev1.ServicePort
	}{
		{
			name:        "ClusterIP with Kubernetes-defaulted protocol and targetPort",
			serviceType: corev1.ServiceTypeClusterIP,
			existing: []corev1.ServicePort{{
				Name:       "mysql",
				Port:       3306,
				Protocol:   corev1.ProtocolTCP,
				TargetPort: intstr.FromInt32(3306),
			}},
			desired: []corev1.ServicePort{{
				Name: "mysql",
				Port: 3306,
			}},
		},
		{
			name:        "NodePort with Kubernetes-defaulted protocol, targetPort, and allocated NodePort",
			serviceType: corev1.ServiceTypeNodePort,
			existing: []corev1.ServicePort{{
				Name:       "mysql",
				Port:       3306,
				Protocol:   corev1.ProtocolTCP,
				TargetPort: intstr.FromInt32(3306),
				NodePort:   30080,
			}},
			desired: []corev1.ServicePort{{
				Name: "mysql",
				Port: 3306,
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			existingSvc := &corev1.Service{
				Spec: corev1.ServiceSpec{
					Type:  tt.serviceType,
					Ports: tt.existing,
				},
			}
			desiredSvc := &corev1.Service{
				Spec: corev1.ServiceSpec{
					Type:  tt.serviceType,
					Ports: tt.desired,
				},
			}
			before := existingSvc.DeepCopy()
			patch := client.MergeFrom(before)

			updateServicePorts(existingSvc, desiredSvc)

			assert.Equal(t, before.Spec.Ports, existingSvc.Spec.Ports)
			data, err := patch.Data(existingSvc)
			require.NoError(t, err)
			assert.JSONEq(t, `{}`, string(data))
		})
	}
}

func TestUpdateServicePorts(t *testing.T) {
	tests := []struct {
		name          string
		serviceType   corev1.ServiceType
		desiredPorts  []corev1.ServicePort
		existingPorts []corev1.ServicePort
		expectedPorts []corev1.ServicePort
	}{
		{
			name:         "adds desired ports when the existing service has no ports",
			desiredPorts: []corev1.ServicePort{{Port: 80}},
			expectedPorts: []corev1.ServicePort{
				{Port: 80, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(80)},
			},
		},
		{
			name: "removes existing ports absent from the desired service",
			desiredPorts: []corev1.ServicePort{
				{Port: 443},
			},
			existingPorts: []corev1.ServicePort{
				{Port: 80},
				{Port: 443},
			},
			expectedPorts: []corev1.ServicePort{
				{Port: 443, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(443)},
			},
		},
		{
			name: "adds desired ports not present in the existing service",
			desiredPorts: []corev1.ServicePort{
				{Port: 80},
				{Port: 443},
			},
			existingPorts: []corev1.ServicePort{
				{Port: 443},
			},
			expectedPorts: []corev1.ServicePort{
				{Port: 80, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(80)},
				{Port: 443, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(443)},
			},
		},
		{
			name: "updates the port name when the port number stays the same",
			desiredPorts: []corev1.ServicePort{
				{Name: "dolt-https", Port: 443},
			},
			existingPorts: []corev1.ServicePort{
				{Name: "http", Port: 443},
			},
			expectedPorts: []corev1.ServicePort{
				{Name: "dolt-https", Port: 443, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(443)},
			},
		},
		{
			name:        "preserves the allocated node port for a NodePort service",
			serviceType: corev1.ServiceTypeNodePort,
			desiredPorts: []corev1.ServicePort{
				{Port: 80},
			},
			existingPorts: []corev1.ServicePort{
				{Port: 80, NodePort: 30080},
			},
			expectedPorts: []corev1.ServicePort{
				{Port: 80, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(80), NodePort: 30080},
			},
		},
		{
			name:        "preserves the allocated node port for a LoadBalancer service",
			serviceType: corev1.ServiceTypeLoadBalancer,
			desiredPorts: []corev1.ServicePort{
				{Port: 80},
			},
			existingPorts: []corev1.ServicePort{
				{Port: 80, NodePort: 30080},
			},
			expectedPorts: []corev1.ServicePort{
				{Port: 80, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(80), NodePort: 30080},
			},
		},
		{
			name:        "uses an explicitly requested node port instead of the existing allocation",
			serviceType: corev1.ServiceTypeNodePort,
			desiredPorts: []corev1.ServicePort{
				{Port: 80, NodePort: 31000},
			},
			existingPorts: []corev1.ServicePort{
				{Port: 80, NodePort: 30080},
			},
			expectedPorts: []corev1.ServicePort{
				{Port: 80, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(80), NodePort: 31000},
			},
		},
		{
			name:        "matches same-numbered ports by protocol and defaults omitted protocol to TCP",
			serviceType: corev1.ServiceTypeNodePort,
			desiredPorts: []corev1.ServicePort{
				{Port: 53},
				{Port: 53, Protocol: corev1.ProtocolUDP},
			},
			existingPorts: []corev1.ServicePort{
				{Port: 53, Protocol: corev1.ProtocolTCP, NodePort: 30053},
				{Port: 53, Protocol: corev1.ProtocolUDP, NodePort: 31053},
			},
			expectedPorts: []corev1.ServicePort{
				{Port: 53, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(53), NodePort: 30053},
				{Port: 53, Protocol: corev1.ProtocolUDP, TargetPort: intstr.FromInt32(53), NodePort: 31053},
			},
		},
		{
			name:        "clears the node port when changing from NodePort to ClusterIP",
			serviceType: corev1.ServiceTypeClusterIP,
			desiredPorts: []corev1.ServicePort{
				{Port: 80},
			},
			existingPorts: []corev1.ServicePort{
				{Port: 80, NodePort: 30080},
			},
			expectedPorts: []corev1.ServicePort{
				{Port: 80, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(80)},
			},
		},
		{
			name: "preserves explicit protocols and numeric or named target ports",
			desiredPorts: []corev1.ServicePort{
				{Name: "dns", Port: 53, Protocol: corev1.ProtocolUDP, TargetPort: intstr.FromInt32(5353)},
				{Name: "web", Port: 80, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromString("http")},
			},
			expectedPorts: []corev1.ServicePort{
				{Name: "dns", Port: 53, Protocol: corev1.ProtocolUDP, TargetPort: intstr.FromInt32(5353)},
				{Name: "web", Port: 80, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromString("http")},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			existingSvc := &corev1.Service{
				Spec: corev1.ServiceSpec{
					Ports: tt.existingPorts,
				},
			}
			desiredSvc := &corev1.Service{
				Spec: corev1.ServiceSpec{
					Type:  tt.serviceType,
					Ports: tt.desiredPorts,
				},
			}

			updateServicePorts(existingSvc, desiredSvc)

			assert.Equal(t, tt.expectedPorts, existingSvc.Spec.Ports)
		})
	}
}
