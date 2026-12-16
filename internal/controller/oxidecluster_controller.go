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
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/paused"
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/oxidecomputer/oxide.go/oxide"

	infrav1 "github.com/oxidecomputer/cluster-api-provider-oxide/api/v1alpha1"
	"github.com/oxidecomputer/cluster-api-provider-oxide/internal/cloud"
)

// OxideClusterReconciler reconciles a OxideCluster object
type OxideClusterReconciler struct {
	client.Client
	Scheme             *runtime.Scheme
	OxideClientFactory cloud.OxideClientFactory
}

// TODO: Audit RBAC permissions.
//
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=oxideclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=oxideclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=oxideclusters/finalizers,verbs=update
//
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=oxidemachines,verbs=get;list;watch
//
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines,verbs=get;list;watch
//
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.23.3/pkg/reconcile
func (r *OxideClusterReconciler) Reconcile(
	ctx context.Context,
	req ctrl.Request,
) (_ ctrl.Result, retErr error) {
	log := logf.FromContext(ctx)

	oxideCluster := &infrav1.OxideCluster{}
	if err := r.Get(ctx, req.NamespacedName, oxideCluster); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	cluster, err := util.GetOwnerCluster(ctx, r.Client, oxideCluster.ObjectMeta)
	if err != nil {
		return ctrl.Result{}, err
	}
	if cluster == nil {
		log.Info("missing ownerRef on OxideCluster", "name", oxideCluster.Name)
		return ctrl.Result{}, nil
	}

	// Set the Paused condition and return early if paused, e.g. during clusterctl move.
	if isPaused, requeue, err := paused.EnsurePausedCondition(
		ctx,
		r.Client,
		cluster,
		oxideCluster,
	); err != nil ||
		isPaused ||
		requeue {
		return ctrl.Result{}, err
	}

	patchHelper, err := patch.NewHelper(oxideCluster, r.Client)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("building patch helper: %w", err)
	}
	defer func() {
		if err := patchHelper.Patch(ctx, oxideCluster); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("patching cluster: %w", err))
		}
	}()

	oxideClient, err := r.OxideClientFactory(ctx, r.Client, oxideCluster)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Reconcile Oxide floating IP, to be attached to an arbitrary control plane instance and used
	// as the control plane endpoint host.
	//
	// TODO: Use a load balancer instead, once Oxide has native load balancing support.
	projectName := oxideCluster.Spec.Project
	ipName := getFloatingIPName(oxideCluster)

	if !oxideCluster.DeletionTimestamp.IsZero() {
		if err := r.ensureFloatingIPDeleted(ctx, oxideClient, projectName, ipName); err != nil {
			return ctrl.Result{}, fmt.Errorf("deleting floating ip: %w", err)
		}
		controllerutil.RemoveFinalizer(oxideCluster, infrav1.ClusterFinalizer)
		return ctrl.Result{}, retErr
	} else if !cluster.DeletionTimestamp.IsZero() {
		log.Info(
			"cluster is being deleted, aborting OxideCluster reconcile",
			"cluster",
			cluster.Name,
		)
		return ctrl.Result{}, nil
	}

	controllerutil.AddFinalizer(oxideCluster, infrav1.ClusterFinalizer)

	ip, err := r.ensureFloatingIPExists(ctx, oxideClient, oxideCluster, projectName, ipName)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("ensuring floating ip: %w", err)
	}
	oxideCluster.Spec.ControlPlaneEndpoint.Host = ip.Ip
	// Use the default port of 6443 if not set. Note: if the user sets a non-default endpoint port,
	// the bindPort on the KubeadmControlPlane must be set to the same value.
	if oxideCluster.Spec.ControlPlaneEndpoint.Port == 0 {
		oxideCluster.Spec.ControlPlaneEndpoint.Port = 6443
	}

	// We consider the OxideCluster to be Ready when the Oxide infrastructure that it manages (i.e.
	// the floating IP) is provisioned. Note that upstream CAPI controllers won't provision
	// Machine/OxideMachine resources until the OxideCluster is Ready, so we must mark Ready here
	// rather than waiting for OxideMachines to be provisioned and attached.
	oxideCluster.Status.Initialization.Provisioned = new(true)
	conditions.Set(oxideCluster, metav1.Condition{
		Type:   clusterv1.ReadyCondition,
		Status: metav1.ConditionTrue,
		Reason: infrav1.ReasonFloatingIPProvisioned,
	})

	if err := r.reconcileFloatingIPAttachment(ctx, oxideClient, oxideCluster, ip); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// reconcileFloatingIPAttachment ensures the floating IP is attached to a provisioned control plane
// instance that isn't being deleted, using the 0th ready one if it needs to move, and sets the
// FloatingIPAttached condition.
func (r *OxideClusterReconciler) reconcileFloatingIPAttachment(
	ctx context.Context,
	oxideClient cloud.OxideClient,
	oxideCluster *infrav1.OxideCluster,
	ip *oxide.FloatingIp,
) error {
	log := logf.FromContext(ctx)

	var machines infrav1.OxideMachineList
	if err := r.List(
		ctx,
		&machines,
		client.InNamespace(oxideCluster.Namespace),
		client.MatchingLabels{
			clusterv1.ClusterNameLabel:         oxideCluster.Name,
			clusterv1.MachineControlPlaneLabel: "",
		},
	); err != nil {
		return fmt.Errorf("listing oxide machines: %w", err)
	}

	// A Machine starts deleting well before its OxideMachine does, and KCP's pre-terminate hook
	// removes the node's etcd member in between. Waiting for the OxideMachine leaves the IP on a
	// dead apiserver, which can keep KCP from ever finishing the hook.
	var owners clusterv1.MachineList
	if err := r.List(
		ctx,
		&owners,
		client.InNamespace(oxideCluster.Namespace),
		client.MatchingLabels{
			clusterv1.ClusterNameLabel:         oxideCluster.Name,
			clusterv1.MachineControlPlaneLabel: "",
		},
	); err != nil {
		return fmt.Errorf("listing machines: %w", err)
	}
	leaving := sets.New[string]()
	for _, owner := range owners.Items {
		if !owner.DeletionTimestamp.IsZero() {
			leaving.Insert(owner.Spec.InfrastructureRef.Name)
		}
	}
	for _, machine := range machines.Items {
		if !machine.DeletionTimestamp.IsZero() {
			leaving.Insert(machine.Name)
		}
	}

	// Candidate target: the first provisioned control plane machine that isn't being deleted.
	var targetInstanceID string
	var skipped []string
	for _, machine := range machines.Items {
		if machine.Spec.ProviderID == "" {
			skipped = append(skipped, machine.Name+": missing providerID")
			continue
		}
		provisioned := machine.Status.Initialization.Provisioned
		if provisioned == nil || !*provisioned {
			skipped = append(skipped, machine.Name+": not provisioned")
			continue
		}
		if leaving.Has(machine.Name) {
			skipped = append(skipped, machine.Name+": being deleted")
			continue
		}
		instanceID, err := cloud.InstanceIDFromProviderID(machine.Spec.ProviderID)
		if err != nil {
			return fmt.Errorf("parsing provider id: %w", err)
		}
		targetInstanceID = instanceID
		break
	}

	// If the floating IP is attached, check whether its holder is one of this cluster's control
	// plane machines, and whether that holder is being deleted.
	shouldAttach := true
	if ip.InstanceId != "" {
		for _, machine := range machines.Items {
			if machine.Spec.ProviderID == "" {
				continue
			}
			instanceID, err := cloud.InstanceIDFromProviderID(machine.Spec.ProviderID)
			if err != nil {
				return fmt.Errorf("parsing provider id: %w", err)
			}
			if instanceID != ip.InstanceId {
				continue
			}
			shouldAttach = false
			// KCP removes the holder's etcd member and apiserver before its instance goes away,
			// and everything reaches the apiserver through this IP. Move it off a deleting holder
			// ahead of time, but only when there's somewhere to move it: an unattached IP is
			// worse than one on a node that's still draining.
			if leaving.Has(machine.Name) && targetInstanceID != "" {
				log.Info(
					"floating ip holder is being deleted; moving",
					"ip",
					ip.Ip,
					"instance",
					ip.InstanceId,
				)
				shouldAttach = true
			}
			break
		}
	}

	if shouldAttach {
		log.Info(
			"finding an instance for floating ip attachment",
			"ip",
			ip.Ip,
			"skipped",
			skipped,
		)

		// If the floating IP is already attached, detach it. This is arguably out of scope for the
		// reconciler, since it's not our responsibility to handle out-of-band changes to the
		// floating IP. But if a deleted cluster failed to clean up its instances or IP, we detach
		// here as a convenience to the user.
		if ip.InstanceId != "" {
			log.Info(
				"floating ip already attached; detaching",
				"ip",
				ip.Ip,
				"instance",
				ip.InstanceId,
			)
			var err error
			ip, err = oxideClient.FloatingIpDetach(ctx, oxide.FloatingIpDetachParams{
				FloatingIp: oxide.NameOrId(ip.Id),
			})
			if err != nil {
				return fmt.Errorf("detaching floating ip: %w", err)
			}
		}

		if targetInstanceID != "" {
			log.Info("attaching floating IP", "ip", ip.Ip, "instance", targetInstanceID)
			var err error
			ip, err = oxideClient.FloatingIpAttach(ctx, oxide.FloatingIpAttachParams{
				FloatingIp: oxide.NameOrId(ip.Id),
				Body: &oxide.FloatingIpAttach{
					Kind:   oxide.FloatingIpParentKindInstance,
					Parent: oxide.NameOrId(targetInstanceID),
				},
			})
			if err != nil {
				return err
			}
		}
	}

	if ip.InstanceId != "" {
		// The floating IP is attached to the correct instance. Assign the cluster the
		// FloatingIPAttached:True condition.
		conditions.Set(oxideCluster, metav1.Condition{
			Type:   infrav1.FloatingIPAttachedCondition,
			Status: metav1.ConditionTrue,
			Reason: infrav1.ReasonFloatingIPAttached,
		})
	} else {
		// The floating IP is provisioned but not attached. Assign the cluster the
		// FloatingIPAttached:False condition.
		conditions.Set(oxideCluster, metav1.Condition{
			Type:   infrav1.FloatingIPAttachedCondition,
			Status: metav1.ConditionFalse,
			Reason: infrav1.ReasonWaitingForControlPlaneMachine,
		})
	}

	return nil
}

// floatingIPAllocator builds an oxide.Allocator to provision the floating IP address:
// * If ControlPlaneEndpoint.Host is set, provision an IP with the desired address.
// * Else if IPPool is set, provision a randomly chosen IP from the desired pool.
// * Else choose an IP from the silo default IP pool, optionally passing the IP type (v4 or v6) if
// specified.
func floatingIPAllocator(oxideCluster *infrav1.OxideCluster) oxide.AddressAllocator {
	endpoint := oxideCluster.Spec.ControlPlaneEndpoint
	if endpoint.Host != "" {
		return oxide.AddressAllocator{
			Value: oxide.AddressAllocatorExplicit{
				Ip: endpoint.Host,
			},
		}
	}
	if oxideCluster.Spec.IPPool != "" {
		return oxide.AddressAllocator{
			Value: oxide.AddressAllocatorAuto{
				PoolSelector: oxide.PoolSelector{
					Value: oxide.PoolSelectorExplicit{
						Pool: oxide.NameOrId(oxideCluster.Spec.IPPool),
					},
				},
			},
		}
	}
	return oxide.AddressAllocator{
		Value: oxide.AddressAllocatorAuto{
			PoolSelector: oxide.PoolSelector{
				Value: oxide.PoolSelectorAuto{
					IpVersion: oxide.IpVersion(oxideCluster.Spec.IPType),
				},
			},
		},
	}
}

// ensureFloatingIPExists creates or views the floating IP.
func (r *OxideClusterReconciler) ensureFloatingIPExists(
	ctx context.Context,
	oxideClient cloud.OxideClient,
	oxideCluster *infrav1.OxideCluster,
	projectName string,
	ipName string,
) (*oxide.FloatingIp, error) {
	var ip *oxide.FloatingIp
	var err error

	ip, err = oxideClient.FloatingIpView(ctx, oxide.FloatingIpViewParams{
		Project:    oxide.NameOrId(projectName),
		FloatingIp: oxide.NameOrId(ipName),
	})
	if err != nil {
		if !errors.Is(err, oxide.ErrObjectNotFound) {
			return nil, fmt.Errorf("fetching existing floating ip: %w", err)
		}

		ip, err = oxideClient.FloatingIpCreate(ctx, oxide.FloatingIpCreateParams{
			Project: oxide.NameOrId(projectName),
			Body: &oxide.FloatingIpCreate{
				Name:             oxide.Name(ipName),
				AddressAllocator: floatingIPAllocator(oxideCluster),
			},
		})
		if err != nil {
			return nil, fmt.Errorf("creating floating ip: %w", err)
		}
	}

	return ip, nil
}

// ensureFloatingIPDeleted deletes the floating IP if it exists.
func (r *OxideClusterReconciler) ensureFloatingIPDeleted(
	ctx context.Context,
	oxideClient cloud.OxideClient,
	projectName string,
	ipName string,
) error {
	if err := oxideClient.FloatingIpDelete(ctx, oxide.FloatingIpDeleteParams{
		Project:    oxide.NameOrId(projectName),
		FloatingIp: oxide.NameOrId(ipName),
	}); err != nil {
		if !errors.Is(err, oxide.ErrObjectNotFound) {
			return err
		}
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *OxideClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	log := mgr.GetLogger().WithValues("controller", "oxidecluster")
	return ctrl.NewControllerManagedBy(mgr).
		For(&infrav1.OxideCluster{}).
		Watches(&infrav1.OxideMachine{}, handler.EnqueueRequestsFromMapFunc(
			r.oxideMachineToOxideCluster,
		)).
		Watches(&clusterv1.Machine{}, handler.EnqueueRequestsFromMapFunc(
			r.oxideMachineToOxideCluster,
		), builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			_, controlPlane := obj.GetLabels()[clusterv1.MachineControlPlaneLabel]
			return controlPlane && !obj.GetDeletionTimestamp().IsZero()
		}))).
		// Reconcile on Cluster pause transitions, e.g. to resume after a clusterctl move unpauses.
		Watches(&clusterv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(
			util.ClusterToInfrastructureMapFunc(
				context.Background(),
				infrav1.GroupVersion.WithKind("OxideCluster"),
				mgr.GetClient(),
				&infrav1.OxideCluster{},
			),
		), builder.WithPredicates(predicates.ClusterPausedTransitions(mgr.GetScheme(), log))).
		Named("oxidecluster").
		Complete(r)
}

// oxideMachineToOxideCluster watches for machine events and requeues the cluster for update if
// needed. Used to ensure that the floating IP is always attached to an instance.
func (r *OxideClusterReconciler) oxideMachineToOxideCluster(
	ctx context.Context,
	obj client.Object,
) []reconcile.Request {
	clusterName, ok := obj.GetLabels()[clusterv1.ClusterNameLabel]
	if !ok {
		return nil
	}
	return []reconcile.Request{
		{Namespace: obj.GetNamespace(), Name: clusterName},
	}

}
