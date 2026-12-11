/*
Copyright 2019 The Machine Controller Authors.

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

package eviction

import (
	"context"
	"errors"
	"testing"

	"go.uber.org/zap"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// Unfortunately we can not directly test `EvictNode` as a List with a fieldSelector
// against a fake client returns nothing.
func TestEvictPods(t *testing.T) {
	tests := []struct {
		Name          string
		Pods          []runtime.Object
		OutputObjects []runtime.Object
	}{
		{
			Name: "TestEvictionsGetCreated",
			Pods: []runtime.Object{
				// The subresource actions in the fakeclient do not contain the name
				// of the actual object anymore but its namespace, hence we test if
				// the correct evictions were created by comparing the namespaces
				// => The namespaces of the pods here _must_ differ
				&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "n1", Name: "pod1"},
					Spec: corev1.PodSpec{NodeName: "node1"}},
				&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "n2", Name: "pod2"},
					Spec: corev1.PodSpec{NodeName: "node1"}},
			},
		},
	}

	for _, test := range tests {
		var literalPods []corev1.Pod
		for _, pod := range test.Pods {
			literalPods = append(literalPods, *(pod.(*corev1.Pod)))
		}
		client := kubefake.NewClientset(test.Pods...)
		t.Run(test.Name, func(t *testing.T) {
			ne := &NodeEviction{kubeClient: client, nodeName: "node1"}
			if errs := ne.evictPods(context.Background(), zap.NewNop().Sugar(), literalPods); len(errs) > 0 {
				t.Fatalf("Got unexpected errors=%v when running evictPods", errs)
			}

			actions := client.Actions()
			for _, pod := range literalPods {
				hasEviction := false
				for _, action := range actions {
					if action.GetSubresource() == "eviction" && action.GetNamespace() == pod.Namespace {
						hasEviction = true
					}
				}
				if !hasEviction {
					t.Errorf("Did not find expected eviction for pod %s/%s", pod.Namespace, pod.Name)
				}
			}
		})
	}
}

func TestEvictPodsReturnsAllErrors(t *testing.T) {
	pods := []corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "n1", Name: "pod1"}, Spec: corev1.PodSpec{NodeName: "node1"}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "n2", Name: "pod2"}, Spec: corev1.PodSpec{NodeName: "node1"}},
	}
	client := kubefake.NewClientset(&pods[0], &pods[1])
	client.PrependReactor("create", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		return true, nil, apierrors.NewInternalError(errors.New("injected eviction failure"))
	})

	ne := &NodeEviction{kubeClient: client, nodeName: "node1"}

	errs := ne.evictPods(context.Background(), zap.NewNop().Sugar(), pods)
	if len(errs) != len(pods) {
		t.Fatalf("expected one error per pod (%d), got %d: %v", len(pods), len(errs), errs)
	}
}
