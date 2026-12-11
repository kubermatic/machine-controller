/*
Copyright 2026 The Machine Controller Authors.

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

package poddeletion

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func TestDeletePodsReturnsOnDeleteErrors(t *testing.T) {
	tests := []struct {
		name           string
		pods           []corev1.Pod
		failingDeletes int
		expectedErrors int
	}{
		{
			name:           "all deletes succeed",
			pods:           []corev1.Pod{newPod("n1", "pod1")},
			failingDeletes: 0,
			expectedErrors: 0,
		},
		{
			name:           "delete fails twice, then would succeed",
			pods:           []corev1.Pod{newPod("n1", "pod1")},
			failingDeletes: 2,
			expectedErrors: 1,
		},
		{
			name:           "deletes keep failing for two pods",
			pods:           []corev1.Pod{newPod("n1", "pod1"), newPod("n2", "pod2")},
			failingDeletes: 100,
			expectedErrors: 2,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var objects []runtime.Object
			for i := range test.pods {
				objects = append(objects, &test.pods[i])
			}
			client := kubefake.NewClientset(objects...)

			failuresLeft := test.failingDeletes
			client.PrependReactor("delete", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
				if failuresLeft > 0 {
					failuresLeft--
					return true, nil, apierrors.NewInternalError(errors.New("injected delete failure"))
				}
				return false, nil, nil
			})

			vc := &NodeVolumeAttachmentsCleanup{kubeClient: client, nodeName: "node1"}

			done := make(chan []error, 1)
			go func() {
				done <- vc.deletePods(context.Background(), zap.NewNop().Sugar(), test.pods)
			}()

			select {
			case errs := <-done:
				if len(errs) != test.expectedErrors {
					t.Fatalf("expected %d errors, got %d: %v", test.expectedErrors, len(errs), errs)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("deletePods did not return within 10s")
			}
		})
	}
}

func TestGetFilteredPodsReturnsListErrors(t *testing.T) {
	va := &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "va1"},
		Spec: storagev1.VolumeAttachmentSpec{
			NodeName: "node1",
			Source:   storagev1.VolumeAttachmentSource{PersistentVolumeName: ptr.To("pv1")},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "n1", Name: "pvc1"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv1"},
	}
	client := kubefake.NewClientset(va, pvc)
	client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(errors.New("injected list failure"))
	})

	vc := &NodeVolumeAttachmentsCleanup{kubeClient: client, nodeName: "node1"}

	if _, err := vc.getFilteredPods(context.Background()); err == nil {
		t.Fatal("expected an error when listing pods fails, got nil")
	}
}

func newPod(namespace, name string) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       corev1.PodSpec{NodeName: "node1"},
	}
}
