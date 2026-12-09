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

package machinedeployment

import (
	"context"
	"errors"
	"testing"

	"go.uber.org/zap"

	"k8c.io/machine-controller/sdk/apis/cluster/common"
	clusterv1alpha1 "k8c.io/machine-controller/sdk/apis/cluster/v1alpha1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	fakectrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestReconcileOldMachineSetsReturnsScaleErrors(t *testing.T) {
	errUpdate := errors.New("injected MachineSet update failure")

	tests := []struct {
		name         string
		oldReplicas  int32
		oldAvailable int32
		newReplicas  int32
		newAvailable int32
	}{
		{
			// The old MachineSet has 2 unhealthy machines, so
			// cleanupUnhealthyReplicas tries to scale it down and fails.
			name:         "cleanup of unhealthy replicas fails",
			oldReplicas:  3,
			oldAvailable: 1,
			newReplicas:  1,
			newAvailable: 1,
		},
		{
			// All old machines are healthy, so cleanup does nothing and
			// scaleDownOldMachineSetsForRollingUpdate tries to scale down and fails.
			name:         "scale down of healthy old replicas fails",
			oldReplicas:  3,
			oldAvailable: 3,
			newReplicas:  1,
			newAvailable: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := clusterv1alpha1.AddToScheme(scheme); err != nil {
				t.Fatalf("failed to build scheme: %v", err)
			}

			updateCalled := false
			client := fakectrlruntimeclient.NewClientBuilder().
				WithScheme(scheme).
				WithInterceptorFuncs(interceptor.Funcs{
					Update: func(_ context.Context, _ ctrlruntimeclient.WithWatch, _ ctrlruntimeclient.Object, _ ...ctrlruntimeclient.UpdateOption) error {
						updateCalled = true
						return errUpdate
					},
				}).
				Build()

			r := &ReconcileMachineDeployment{Client: client}

			deployment := &clusterv1alpha1.MachineDeployment{
				ObjectMeta: metav1.ObjectMeta{Name: "md", Namespace: "kube-system"},
				Spec: clusterv1alpha1.MachineDeploymentSpec{
					Replicas: ptr.To[int32](3),
					Strategy: &clusterv1alpha1.MachineDeploymentStrategy{
						Type: common.RollingUpdateMachineDeploymentStrategyType,
						RollingUpdate: &clusterv1alpha1.MachineRollingUpdateDeployment{
							MaxSurge:       ptr.To(intstr.FromInt32(1)),
							MaxUnavailable: ptr.To(intstr.FromInt32(1)),
						},
					},
				},
			}
			oldMS := &clusterv1alpha1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{Name: "md-old", Namespace: "kube-system"},
				Spec:       clusterv1alpha1.MachineSetSpec{Replicas: ptr.To(test.oldReplicas)},
				Status:     clusterv1alpha1.MachineSetStatus{AvailableReplicas: test.oldAvailable},
			}
			newMS := &clusterv1alpha1.MachineSet{
				ObjectMeta: metav1.ObjectMeta{Name: "md-new", Namespace: "kube-system"},
				Spec:       clusterv1alpha1.MachineSetSpec{Replicas: ptr.To(test.newReplicas)},
				Status:     clusterv1alpha1.MachineSetStatus{AvailableReplicas: test.newAvailable},
			}

			oldMSs := []*clusterv1alpha1.MachineSet{oldMS}
			allMSs := []*clusterv1alpha1.MachineSet{oldMS, newMS}

			err := r.reconcileOldMachineSets(context.Background(), zap.NewNop().Sugar(), allMSs, oldMSs, newMS, deployment)

			if !updateCalled {
				t.Fatal("expected a MachineSet update, but none was made")
			}
			if !errors.Is(err, errUpdate) {
				t.Fatalf("expected the update error to be returned, got: %v", err)
			}
		})
	}
}
