/*
Copyright 2026.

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

package config

import (
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
)

// fakeDiscovery overrides only the discovery call used by isOCP.
type fakeDiscovery struct {
	discovery.DiscoveryInterface
	resources *metav1.APIResourceList
	err       error
}

func (f *fakeDiscovery) ServerResourcesForGroupVersion(string) (*metav1.APIResourceList, error) {
	return f.resources, f.err
}

func TestIsOCP(t *testing.T) {
	openshiftOperatorGV := openshiftResourceGroup + "/" + openshiftResourceVersion

	testCases := []struct {
		name        string
		discovery   *fakeDiscovery
		expected    bool
		expectedErr bool
	}{
		{
			name: "OpenShift: OpenShiftAPIServer is served",
			discovery: &fakeDiscovery{resources: &metav1.APIResourceList{
				GroupVersion: openshiftOperatorGV,
				APIResources: []metav1.APIResource{{Kind: "IngressController"}, {Kind: openshiftKind}},
			}},
			expected: true,
		},
		{
			name: "group served without OpenShiftAPIServer",
			discovery: &fakeDiscovery{resources: &metav1.APIResourceList{
				GroupVersion: openshiftOperatorGV,
				APIResources: []metav1.APIResource{{Kind: "IngressController"}},
			}},
			expected: false,
		},
		{
			name: "vanilla Kubernetes: group not served",
			discovery: &fakeDiscovery{
				err: apierrors.NewNotFound(schema.GroupResource{Group: openshiftResourceGroup}, ""),
			},
			expected: false,
		},
		{
			name:        "discovery failure is propagated",
			discovery:   &fakeDiscovery{err: errors.New("connection refused")},
			expectedErr: true,
		},
		{
			name: "non-NotFound API error is propagated",
			discovery: &fakeDiscovery{
				err: apierrors.NewForbidden(schema.GroupResource{Group: openshiftResourceGroup}, "", errors.New("denied")),
			},
			expectedErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := isOCP(tc.discovery)
			if tc.expectedErr {
				if err == nil {
					t.Fatalf("expected an error, got none")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.expected {
				t.Errorf("expected isOCP=%t, got %t", tc.expected, got)
			}
		})
	}
}
