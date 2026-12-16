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

package controller

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav1 "github.com/oxidecomputer/cluster-api-provider-oxide/api/v1alpha1"
	"github.com/oxidecomputer/cluster-api-provider-oxide/internal/cloud"
	"github.com/oxidecomputer/cluster-api-provider-oxide/internal/cloud/mock"
	"github.com/oxidecomputer/oxide.go/oxide"
)

// httpErr constructs an *oxide.HTTPError with a stub HTTPResponse so that its
// Error() method can be called without nil-dereferencing.
func httpErr(code string) *oxide.HTTPError {
	return &oxide.HTTPError{
		ErrorResponse: &oxide.ErrorResponse{ErrorCode: code},
		HTTPResponse:  &http.Response{Request: &http.Request{}},
	}
}

// newPauseTestScheme builds a scheme with the CAPI and Oxide types registered.
func newPauseTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clusterv1.AddToScheme(scheme))
	require.NoError(t, infrav1.AddToScheme(scheme))
	return scheme
}

// getPausedCondition re-fetches obj and returns its Paused condition, or nil if unset.
func getPausedCondition(t *testing.T, c client.Client, obj interface {
	client.Object
	conditions.Getter
}) *metav1.Condition {
	t.Helper()
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatalf("getting %T: %v", obj, err)
	}
	return conditions.Get(obj, clusterv1.PausedCondition)
}

func TestOxideClusterReconcilePaused(t *testing.T) {
	scheme := newPauseTestScheme(t)
	cluster := &clusterv1.Cluster{
		Name: "test", Namespace: "default",
		Spec: clusterv1.ClusterSpec{Paused: new(true)},
	}
	oxideCluster := &infrav1.OxideCluster{
		Name:      "test",
		Namespace: "default",
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: clusterv1.GroupVersion.String(),
			Kind:       "Cluster",
			Name:       "test",
			UID:        "test-uid",
		}},
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(cluster, oxideCluster).
		WithStatusSubresource(&infrav1.OxideCluster{}).
		Build()

	factoryCalls := 0
	r := &OxideClusterReconciler{
		Client: k8sClient,
		Scheme: scheme,
		OxideClientFactory: func(context.Context, client.Client, *infrav1.OxideCluster) (cloud.OxideClient, error) {
			factoryCalls++
			return nil, errors.New("halting test reconcile")
		},
	}
	ctx := context.Background()
	req := ctrl.Request{Namespace: "default", Name: "test"}

	// While paused, the first reconcile sets the Paused condition and requeues, and subsequent
	// reconciles skip. The Oxide client must never be constructed.
	for range 2 {
		result, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)
	}
	require.Equal(t, 0, factoryCalls)
	cond := getPausedCondition(t, k8sClient, oxideCluster)
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionTrue, cond.Status)

	// Unpause the Cluster. The next reconcile only flips the Paused condition; the one after
	// resumes normal reconciliation and constructs the Oxide client.
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	cluster.Spec.Paused = new(false)
	require.NoError(t, k8sClient.Update(ctx, cluster))

	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 0, factoryCalls)
	cond = getPausedCondition(t, k8sClient, oxideCluster)
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionFalse, cond.Status)

	_, err = r.Reconcile(ctx, req)
	require.ErrorContains(t, err, "halting test reconcile")
	require.Equal(t, 1, factoryCalls)
}

func TestEnsureFloatingIPExists(t *testing.T) {
	wantIP := &oxide.FloatingIp{
		Id: "ip-id",
		Ip: "1.2.3.4",
	}

	for _, tc := range []struct {
		name    string
		setup   func(*mock.MockOxideClient)
		wantErr string
	}{
		{
			name: "create",
			setup: func(m *mock.MockOxideClient) {
				m.EXPECT().FloatingIpView(gomock.Any(), gomock.Any()).Return(nil, httpErr("ObjectNotFound"))
				m.EXPECT().FloatingIpCreate(gomock.Any(), gomock.Any()).Return(wantIP, nil)
			},
		},
		{
			name: "adopt",
			setup: func(m *mock.MockOxideClient) {
				m.EXPECT().FloatingIpView(gomock.Any(), gomock.Any()).Return(wantIP, nil)
			},
		},
		{
			name: "create error",
			setup: func(m *mock.MockOxideClient) {
				m.EXPECT().FloatingIpView(gomock.Any(), gomock.Any()).Return(nil, httpErr("ObjectNotFound"))
				m.EXPECT().FloatingIpCreate(gomock.Any(), gomock.Any()).Return(nil, httpErr("InternalError"))
			},
			wantErr: "creating floating ip",
		},
		{
			name: "view error",
			setup: func(m *mock.MockOxideClient) {
				m.EXPECT().FloatingIpView(gomock.Any(), gomock.Any()).Return(nil, httpErr("InternalError"))
			},
			wantErr: "fetching existing floating ip",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			oxideClient := mock.NewMockOxideClient(ctrl)
			tc.setup(oxideClient)

			cluster := &infrav1.OxideCluster{
				Spec: infrav1.OxideClusterSpec{IPPool: "default"},
			}
			r := OxideClusterReconciler{}
			gotIP, gotErr := r.ensureFloatingIPExists(
				context.Background(),
				oxideClient,
				cluster,
				"project",
				"ip-name",
			)
			if tc.wantErr != "" {
				require.ErrorContains(t, gotErr, tc.wantErr)
				require.Nil(t, gotIP)
			} else {
				require.NoError(t, gotErr)
				require.Equal(t, wantIP, gotIP)
			}
		})
	}
}

func TestEnsureFloatingIPDeleted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(*mock.MockOxideClient)
		wantErr string
	}{
		{
			name: "delete",
			setup: func(m *mock.MockOxideClient) {
				m.EXPECT().FloatingIpDelete(gomock.Any(), gomock.Any()).Return(nil)
			},
		},
		{
			name: "gone",
			setup: func(m *mock.MockOxideClient) {
				m.EXPECT().FloatingIpDelete(gomock.Any(), gomock.Any()).Return(httpErr("ObjectNotFound"))
			},
		},
		{
			name: "delete error",
			setup: func(m *mock.MockOxideClient) {
				m.EXPECT().FloatingIpDelete(gomock.Any(), gomock.Any()).Return(httpErr("InternalError"))
			},
			wantErr: "InternalError",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			oxideClient := mock.NewMockOxideClient(ctrl)
			tc.setup(oxideClient)

			r := OxideClusterReconciler{}
			gotErr := r.ensureFloatingIPDeleted(
				context.Background(),
				oxideClient,
				"project",
				"ip-name",
			)
			if tc.wantErr != "" {
				require.ErrorContains(t, gotErr, tc.wantErr)
			} else {
				require.NoError(t, gotErr)
			}
		})
	}
}

func TestFloatingIPAllocator(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster *infrav1.OxideCluster
		want    oxide.AddressAllocator
	}{
		{
			name: "endpoint specified",
			cluster: &infrav1.OxideCluster{
				Spec: infrav1.OxideClusterSpec{
					ControlPlaneEndpoint: clusterv1.APIEndpoint{
						Host: "1.2.3.4",
					},
				},
			},
			want: oxide.AddressAllocator{
				Value: oxide.AddressAllocatorExplicit{
					Ip: "1.2.3.4",
				},
			},
		},
		{
			name: "pool specified",
			cluster: &infrav1.OxideCluster{
				Spec: infrav1.OxideClusterSpec{
					IPPool: "not-default",
				},
			},
			want: oxide.AddressAllocator{
				Value: oxide.AddressAllocatorAuto{
					PoolSelector: oxide.PoolSelector{
						Value: oxide.PoolSelectorExplicit{
							Pool: oxide.NameOrId("not-default"),
						},
					},
				},
			},
		},
		{
			name: "type specified",
			cluster: &infrav1.OxideCluster{
				Spec: infrav1.OxideClusterSpec{
					IPType: "v6",
				},
			},
			want: oxide.AddressAllocator{
				Value: oxide.AddressAllocatorAuto{
					PoolSelector: oxide.PoolSelector{
						Value: oxide.PoolSelectorAuto{
							IpVersion: oxide.IpVersion("v6"),
						},
					},
				},
			},
		},
		{
			name:    "default",
			cluster: &infrav1.OxideCluster{},
			want: oxide.AddressAllocator{
				Value: oxide.AddressAllocatorAuto{
					PoolSelector: oxide.PoolSelector{
						Value: oxide.PoolSelectorAuto{
							IpVersion: oxide.IpVersion(""),
						},
					},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := floatingIPAllocator(tc.cluster)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestReconcileFloatingIPAttachment(t *testing.T) {
	const (
		oldID = "11111111-1111-1111-1111-111111111111"
		newID = "22222222-2222-2222-2222-222222222222"
		other = "33333333-3333-3333-3333-333333333333"
	)
	now := metav1.Now()
	machine := func(name, instanceID string, provisioned, deleting bool) *infrav1.OxideMachine {
		m := &infrav1.OxideMachine{
			Name:      name,
			Namespace: "default",
			Labels: map[string]string{
				clusterv1.ClusterNameLabel:         "test",
				clusterv1.MachineControlPlaneLabel: "",
			},
			Spec: infrav1.OxideMachineSpec{ProviderID: "oxide://" + instanceID},
			Status: infrav1.OxideMachineStatus{
				Initialization: infrav1.OxideMachineInitializationStatus{Provisioned: &provisioned},
			},
		}
		if deleting {
			m.DeletionTimestamp = &now
			m.Finalizers = []string{"test"}
		}
		return m
	}
	owner := func(name string, deleting bool) *clusterv1.Machine {
		m := &clusterv1.Machine{
			Name:      name + "-machine",
			Namespace: "default",
			Labels: map[string]string{
				clusterv1.ClusterNameLabel:         "test",
				clusterv1.MachineControlPlaneLabel: "",
			},
			Spec: clusterv1.MachineSpec{
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{Name: name},
			},
		}
		if deleting {
			m.DeletionTimestamp = &now
			m.Finalizers = []string{"test"}
		}
		return m
	}
	attached := func(instanceID string) *oxide.FloatingIp {
		return &oxide.FloatingIp{Id: "ip-id", Ip: "10.0.0.1", InstanceId: instanceID}
	}
	expectMove := func(m *mock.MockOxideClient, from, to string) {
		if from != "" {
			m.EXPECT().
				FloatingIpDetach(gomock.Any(), oxide.FloatingIpDetachParams{FloatingIp: "ip-id"}).
				Return(attached(""), nil)
		}
		m.EXPECT().FloatingIpAttach(gomock.Any(), oxide.FloatingIpAttachParams{
			FloatingIp: "ip-id",
			Body: &oxide.FloatingIpAttach{
				Kind:   oxide.FloatingIpParentKindInstance,
				Parent: oxide.NameOrId(to),
			},
		}).Return(attached(to), nil)
	}

	tests := []struct {
		name         string
		machines     []*infrav1.OxideMachine
		owners       []*clusterv1.Machine
		ip           *oxide.FloatingIp
		setup        func(*mock.MockOxideClient)
		wantAttached bool
	}{
		{
			name: "attached to a live control plane machine is left alone",
			machines: []*infrav1.OxideMachine{
				machine("old", oldID, true, false),
				machine("new", newID, true, false),
			},
			ip:           attached(oldID),
			setup:        func(*mock.MockOxideClient) {},
			wantAttached: true,
		},
		{
			name: "attached to a deleting machine moves to a live one",
			machines: []*infrav1.OxideMachine{
				machine("old", oldID, true, true),
				machine("new", newID, true, false),
			},
			ip:           attached(oldID),
			setup:        func(m *mock.MockOxideClient) { expectMove(m, oldID, newID) },
			wantAttached: true,
		},
		{
			name: "attached to a machine whose Machine is deleting moves to a live one",
			machines: []*infrav1.OxideMachine{
				machine("old", oldID, true, false),
				machine("new", newID, true, false),
			},
			owners:       []*clusterv1.Machine{owner("old", true), owner("new", false)},
			ip:           attached(oldID),
			setup:        func(m *mock.MockOxideClient) { expectMove(m, oldID, newID) },
			wantAttached: true,
		},
		{
			name: "unattached skips a machine whose Machine is deleting",
			machines: []*infrav1.OxideMachine{
				machine("old", oldID, true, false),
				machine("new", newID, true, false),
			},
			owners:       []*clusterv1.Machine{owner("old", true), owner("new", false)},
			ip:           attached(""),
			setup:        func(m *mock.MockOxideClient) { expectMove(m, "", newID) },
			wantAttached: true,
		},
		{
			name: "attached to a deleting machine stays when nothing else is ready",
			machines: []*infrav1.OxideMachine{
				machine("old", oldID, true, true),
				machine("new", newID, false, false),
			},
			ip:           attached(oldID),
			setup:        func(*mock.MockOxideClient) {},
			wantAttached: true,
		},
		{
			name: "unattached attaches to the first live machine",
			machines: []*infrav1.OxideMachine{
				machine("old", oldID, true, true),
				machine("new", newID, true, false),
			},
			ip:           attached(""),
			setup:        func(m *mock.MockOxideClient) { expectMove(m, "", newID) },
			wantAttached: true,
		},
		{
			name:         "attached to a foreign instance is moved",
			machines:     []*infrav1.OxideMachine{machine("new", newID, true, false)},
			ip:           attached(other),
			setup:        func(m *mock.MockOxideClient) { expectMove(m, other, newID) },
			wantAttached: true,
		},
		{
			name:         "unattached with no ready machine stays unattached",
			machines:     []*infrav1.OxideMachine{machine("new", newID, false, false)},
			ip:           attached(""),
			setup:        func(*mock.MockOxideClient) {},
			wantAttached: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newPauseTestScheme(t)
			objs := make([]client.Object, 0, len(tc.machines))
			for _, m := range tc.machines {
				objs = append(objs, m)
			}
			for _, m := range tc.owners {
				objs = append(objs, m)
			}
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
			oxideClient := mock.NewMockOxideClient(gomock.NewController(t))
			tc.setup(oxideClient)

			oxideCluster := &infrav1.OxideCluster{Name: "test", Namespace: "default"}
			r := OxideClusterReconciler{Client: k8sClient, Scheme: scheme}
			require.NoError(
				t,
				r.reconcileFloatingIPAttachment(
					context.Background(),
					oxideClient,
					oxideCluster,
					tc.ip,
				),
			)

			cond := conditions.Get(oxideCluster, infrav1.FloatingIPAttachedCondition)
			require.NotNil(t, cond)
			if tc.wantAttached {
				require.Equal(t, metav1.ConditionTrue, cond.Status)
			} else {
				require.Equal(t, metav1.ConditionFalse, cond.Status)
			}
		})
	}
}
