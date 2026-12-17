/*
Copyright 2026 SPIRE Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestEndpointSlicePodUIDs(t *testing.T) {
	podRef := func(uid string) *corev1.ObjectReference {
		return &corev1.ObjectReference{Kind: "Pod", UID: types.UID(uid)}
	}
	boolPtr := func(b bool) *bool { return &b }

	for _, tt := range []struct {
		name      string
		endpoints []discoveryv1.Endpoint
		expected  []string
	}{
		{
			name:     "no endpoints",
			expected: nil,
		},
		{
			name: "ready and not ready pods are indexed",
			endpoints: []discoveryv1.Endpoint{
				{TargetRef: podRef("ready"), Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}},
				{TargetRef: podRef("not-ready"), Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(false)}},
				{TargetRef: podRef("unknown")},
			},
			expected: []string{"ready", "not-ready", "unknown"},
		},
		{
			name: "terminating pods are only indexed while ready",
			endpoints: []discoveryv1.Endpoint{
				{TargetRef: podRef("terminating"), Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(false), Terminating: boolPtr(true)}},
				{TargetRef: podRef("terminating-published"), Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true), Terminating: boolPtr(true)}},
			},
			expected: []string{"terminating-published"},
		},
		{
			name: "non pod targets are ignored",
			endpoints: []discoveryv1.Endpoint{
				{},
				{TargetRef: &corev1.ObjectReference{Kind: "Node", UID: "node"}},
				{TargetRef: podRef("")},
				{TargetRef: podRef("pod")},
			},
			expected: []string{"pod"},
		},
		{
			name: "duplicate pods are indexed once",
			endpoints: []discoveryv1.Endpoint{
				{TargetRef: podRef("pod"), Addresses: []string{"10.0.0.1"}},
				{TargetRef: podRef("pod"), Addresses: []string{"fd00::1"}},
			},
			expected: []string{"pod"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, endpointSlicePodUIDs(&discoveryv1.EndpointSlice{Endpoints: tt.endpoints}))
		})
	}
}
