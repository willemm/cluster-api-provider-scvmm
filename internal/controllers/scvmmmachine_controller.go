/*
Copyright 2024.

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

package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/cluster-api/util/annotations"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ipamv1 "sigs.k8s.io/cluster-api/api/ipam/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/willemm/cluster-api-provider-scvmm/api/v1alpha1"
	infrav1 "github.com/willemm/cluster-api-provider-scvmm/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

const (
	VmCreated  = "VmCreated"  // Creation started
	VmRunning  = "VmRunning"  // VM running
	VmDeleting = "VmDeleting" // VM being deleted

	// Cluster-Api related statuses
	WaitingForClusterInfrastructureReason = "WaitingForClusterInfrastructure"
	WaitingForControlPlaneAvailableReason = "WaitingForControlplaneAvailable"
	WaitingForBootstrapDataReason         = "WaitingForBootstrapData"
	WaitingForOwnerReason                 = "WaitingForOwner"
	ClusterNotAvailableReason             = "ClusterNotAvailable"
	ProviderNotAvailableReason            = "ProviderNotAvailable"
	MissingClusterReason                  = "MissingCluster"

	VmCreatingReason           = "VmCreating"
	VmUpdatingPropertiesReason = "VmUpdatingProperties"
	VmUpdatingCloudInitReason  = "VmUpdatingCloudInit"
	VmUpdatingDisksReason      = "VmUpdatingDisks"
	VmUpdatingNetworkReason    = "VmUpdatingNetwork"
	VmStartingReason           = "VmStarting"
	VmDeletingDisksReason      = "VmDeletingDisks"
	VmDeletingDisksDoneReason  = "VmDeletingDisksDone"
	VmDeletingReason           = "VmDeleting"
	VmRunningReason            = "VmRunning"
	VmFailedReason             = "VmFailed"

	MachineFinalizer = "scvmmmachine.finalizers.cluster.x-k8s.io"
)

// Are global variables bad? Dunno, this one seems fine because it caches an env var
var (
	ExtraDebug bool = false

	cloudInitDeviceTypeFunctions = map[string]string{
		"":       "AddISOToVM",
		"dvd":    "AddISOToVM",
		"floppy": "AddFloppyToVM",
		"scsi":   "AddVHDToVM",
		"ide":    "AddVHDToVM",
	}

	scvmmCallTries = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "scvmm",
			Subsystem: "calls",
			Name:      "tries_total",
			Help:      "Number of retries on scvmm call",
		},
		[]string{"function", "ge"},
	)
	scvmmCallWaits = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "scvmm",
			Subsystem: "calls",
			Name:      "waits_total",
			Help:      "Number of waits on scvmm call",
		},
		[]string{"function"},
	)
)

// ScvmmMachineReconciler reconciles a ScvmmMachine object
type ScvmmMachineReconciler struct {
	client.Client
	recorder record.EventRecorder
}

//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=scvmmmachines,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=scvmmmachines/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=scvmmmachines/finalizers,verbs=update
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=scvmmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=scvmmclusters,verbs=get;list;watch
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=scvmmnamepools,verbs=get;list;watch
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=scvmmnamepools/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters;machines,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets;,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=events;,verbs=create;patch

func (r *ScvmmMachineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	log.V(1).Info("Fetching scvmmmachine")
	// Fetch the instance
	scvmmMachine := &infrav1.ScvmmMachine{}
	if err := r.Get(ctx, req.NamespacedName, scvmmMachine); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Workaround bug in patchhelper
	if scvmmMachine.Spec.Disks != nil {
		for i, d := range scvmmMachine.Spec.Disks {
			if d.Size == nil {
				scvmmMachine.Spec.Disks[i].Size = resource.NewQuantity(0, resource.BinarySI)
			}
		}
	}

	patchHelper, err := patch.NewHelper(scvmmMachine, r)
	if err != nil {
		return ctrl.Result{}, errors.Wrap(err, "Get patchhelper")
	}
	ctx = context.WithValue(ctx, "patchHelper", patchHelper)

	if !scvmmMachine.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, scvmmMachine)
	}

	var cluster *clusterv1.Cluster
	var machine *clusterv1.Machine
	// If the user provides a bootstrap section in the scvmmmachine, assume it's a standalone machine
	// Otherwise get the owning machine, cluster, etc.
	if scvmmMachine.Spec.Bootstrap == nil {
		log.V(1).Info("Fetching machine")
		// Fetch the Machine.
		machine, err = util.GetOwnerMachine(ctx, r.Client, scvmmMachine.ObjectMeta)
		if err != nil {
			return ctrl.Result{}, errors.Wrap(err, "Get owner machine")
		}
		if machine == nil {
			log.Info("Waiting for Machine Controller to set OwnerRef on ScvmmMachine")
			return r.patchReasonCondition(ctx, scvmmMachine, 0, nil, VmCreated, WaitingForOwnerReason, "")
		}

		log = log.WithValues("machine", machine.Name)

		log.V(1).Info("Fetching cluster")
		// Fetch the Cluster.
		cluster, err = util.GetClusterFromMetadata(ctx, r.Client, machine.ObjectMeta)
		if err != nil {
			log.Info("ScvmmMachine owner Machine is missing cluster label or cluster does not exist")
			return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, MissingClusterReason, "ScvmmMachine owner Machine is missing cluster label or cluster does not exist")
		}
		if cluster == nil {
			log.Info(fmt.Sprintf("Please associate this machine with a cluster using the label %s: <name of cluster>", clusterv1.ClusterNameLabel))
			return r.patchReasonCondition(ctx, scvmmMachine, 0, nil, VmCreated, MissingClusterReason, "Please associate this machine with a cluster using the label %s: <name of cluster>", clusterv1.ClusterNameLabel)
		}

		log = log.WithValues("cluster", cluster.Name)

		// Copy cluster provider ref to machine because the cluster can go away on deletion
		// and then we wouldn't have access to it any more
		if scvmmMachine.Spec.ProviderRef == nil || scvmmMachine.Spec.Cloud == "" || scvmmMachine.Spec.HostGroup == "" {
			// Fetch the Scvmm Cluster to get the providerRef.
			scvmmClusterName := client.ObjectKey{
				Namespace: cluster.Namespace,
				Name:      cluster.Spec.InfrastructureRef.Name,
			}
			log.V(1).Info("Fetching scvmmcluster", "scvmmClusterName", scvmmClusterName)
			scvmmCluster := &infrav1.ScvmmCluster{}
			if err := r.Client.Get(ctx, scvmmClusterName, scvmmCluster); err != nil {
				log.Info("ScvmmCluster is not available yet", "error", err)
				return r.patchReasonCondition(ctx, scvmmMachine, 0, nil, VmCreated, ClusterNotAvailableReason, "")
			}
			scvmmMachine.Spec.ProviderRef = scvmmCluster.Spec.ProviderRef
			// Get cloud and hostgroup from failureDomains if needed
			if scvmmMachine.Spec.Cloud == "" || scvmmMachine.Spec.HostGroup == "" {
				if machine.Spec.FailureDomain == "" {
					return ctrl.Result{}, fmt.Errorf("missing failureDomain")
				}
				fd, ok := scvmmCluster.Spec.FailureDomains[machine.Spec.FailureDomain]
				if !ok {
					return ctrl.Result{}, fmt.Errorf("unknown failureDomain %s", machine.Spec.FailureDomain)
				}
				scvmmMachine.Spec.Cloud = fd.Cloud
				scvmmMachine.Spec.HostGroup = fd.HostGroup
				if scvmmMachine.Spec.Networking == nil {
					scvmmMachine.Spec.Networking = fd.Networking
				}
			}
		}

		// Check if the infrastructure is ready, otherwise return and wait for the cluster object to be updated
		if cluster.Status.Initialization.InfrastructureProvisioned == nil ||
			*cluster.Status.Initialization.InfrastructureProvisioned == false {
			log.Info("Waiting for ScvmmCluster Controller to create cluster infrastructure")
			return r.patchReasonCondition(ctx, scvmmMachine, 0, nil, VmCreated, WaitingForClusterInfrastructureReason, "")
		}
	}

	log.V(1).Info("Check finalizer")
	if !controllerutil.ContainsFinalizer(scvmmMachine, MachineFinalizer) {
		log.V(1).Info("Add finalizer")
		controllerutil.AddFinalizer(scvmmMachine, MachineFinalizer)
		if err := patchScvmmMachine(ctx, scvmmMachine); err != nil {
			log.Error(err, "Failed to patch scvmmMachine", "scvmmmachine", scvmmMachine)
			return ctrl.Result{}, err
		}
	}

	// Hard skip if cluster exists and is paused, or if the clusterless scvmmmachine has a paused annotation.
	if (cluster != nil && annotations.IsPaused(cluster, machine)) || (annotations.HasPaused(scvmmMachine)) {
		log.Info("Cluster is Paused or ScvmmMachine has paused Annotation, skipping reconciliation")
		return ctrl.Result{}, nil
	}

	// Handle non-deleted machines
	return r.reconcileNormal(ctx, cluster, machine, scvmmMachine)
}

func baseName(path string) string {
	return path[strings.LastIndexAny(path, "\\/")+1:]
}

func (r *ScvmmMachineReconciler) reconcileNormal(ctx context.Context, cluster *clusterv1.Cluster, machine *clusterv1.Machine, scvmmMachine *infrav1.ScvmmMachine) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx).WithValues("scvmmmachine", scvmmMachine.Name)
	ctx = ctrl.LoggerInto(ctx, log)

	// Claim persistent disks first, so createvm can add them if possible
	if err := r.vmClaimPersistentDisks(ctx, scvmmMachine); err != nil {
		return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "Failed claiming persistent disk from pool")
	}

	log.Info("Doing reconciliation of ScvmmMachine")
	vm, err := r.getVM(ctx, scvmmMachine)
	if err != nil {
		return ctrl.Result{}, err
	}
	if vm.Id == "" {
		if scvmmMachine.Spec.VMName == "" {
			return r.setVMName(ctx, scvmmMachine)
		}
		// Never create a second VM if a previous attempt already created one whose result got lost
		// (winrm timeout, failed patch, ...). SCVMM allows duplicate VM names, so it won't stop us.
		existing, err := r.findOwnedVM(ctx, scvmmMachine)
		if err != nil {
			return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "Failed to check if VM was already created in SCVMM")
		}
		if existing.Id != "" {
			log.Info("Found VM that was already created for this ScvmmMachine, adopting it", "id", existing.Id)
			recordVM(scvmmMachine, existing)
			return r.patchReasonCondition(ctx, scvmmMachine, 10, nil, VmCreated, VmCreatingReason, "Adopted existing VM %s", scvmmMachine.Spec.VMName)
		}
		if err := r.reconcileIPAddressClaims(ctx, scvmmMachine); err != nil {
			return ctrl.Result{}, err
		}
		if !hasAllClaimedIPAddresses(scvmmMachine.Spec.Networking) {
			return r.patchReasonCondition(ctx, scvmmMachine, 0, nil, VmCreated, WaitingForIPAddressReason, "")
		}
		ciPath := ""
		if vmNeedsCloudInit("", scvmmMachine, VMResult{}) {
			log.V(1).Info("Get provider")
			provider, err := getProvider(scvmmMachine.Spec.ProviderRef)
			if err != nil {
				log.Error(err, "Failed to get provider")
				return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, ProviderNotAvailableReason, "")
			}
			// Only support scsi vhdx for adding on creation
			if provider.CloudInit.DeviceType == "scsi" {
				ciPath, err = cloudInitPath(ctx, provider, scvmmMachine)
				if err != nil {
					log.Error(err, "Failed to get cloud init path")
					return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, ProviderNotAvailableReason, "")
				}
				res, err := r.addCloudInitToVM(ctx, cluster, machine, provider, scvmmMachine, VMResult{}, ciPath)
				if err != nil {
					return res, err
				}
			}
		}
		return r.createVM(ctx, scvmmMachine, ciPath)
	}

	if err := r.vmUpdatePersistentDisks(ctx, scvmmMachine, vm); err != nil {
		return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "Failed updating persistent disk resources")
	}

	// Create IPAddressClaims after we create the VM because we need vm name
	if err := r.reconcileIPAddressClaims(ctx, scvmmMachine); err != nil {
		return ctrl.Result{}, err
	}

	if vm.Status == "UnderCreation" || vm.Status == "UnderUpdate" {
		log.V(1).Info("Creating, Requeue")
		return r.patchReasonCondition(ctx, scvmmMachine, 15, nil, VmCreated, "", "")
	}
	log.V(1).Info("Machine is there, fill in status")
	conditions.Set(scvmmMachine, metav1.Condition{
		Status:  metav1.ConditionTrue,
		Type:    VmCreated,
		Reason:  VmCreated,
		Message: "VM Created",
	})

	// Check if scvmm server set static ip addresses
	if vmNeedsStaticAddresses(scvmmMachine, vm) {
		return r.setStaticAddresses(ctx, scvmmMachine)
	}
	// expandDisks also adds persistent disks if needed
	if vmNeedsExpandDisks(scvmmMachine, vm) {
		return r.expandDisks(ctx, scvmmMachine)
	}
	if vm.Status == "PowerOff" {
		if err := r.addVMSpec(ctx, scvmmMachine); err != nil {
			return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "Failed calling add spec function")
		}
		if !hasAllIPAddresses(scvmmMachine.Spec.Networking) {
			return r.patchReasonCondition(ctx, scvmmMachine, 0, nil, VmCreated, WaitingForIPAddressReason, "")
		}

		log.V(1).Info("Get provider")
		provider, err := getProvider(scvmmMachine.Spec.ProviderRef)
		if err != nil {
			log.Error(err, "Failed to get provider")
			return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, ProviderNotAvailableReason, "")
		}

		ciPath, err := cloudInitPath(ctx, provider, scvmmMachine)
		if err != nil {
			log.Error(err, "Failed to get cloud init path")
			return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, ProviderNotAvailableReason, "")
		}
		if vmNeedsCloudInit(ciPath, scvmmMachine, vm) {
			return r.addCloudInitToVM(ctx, cluster, machine, provider, scvmmMachine, vm, ciPath)
		}
		if (scvmmMachine.Spec.Tag != "" && vm.Tag != scvmmMachine.Spec.Tag) || !equalStringMap(scvmmMachine.Spec.CustomProperty, vm.CustomProperty) {
			return r.setVMProperties(ctx, scvmmMachine)
		}
		return r.startVM(ctx, provider, scvmmMachine)
	}
	// Support changing properties or tags
	if (scvmmMachine.Spec.Tag != "" && vm.Tag != scvmmMachine.Spec.Tag) || !equalStringMap(scvmmMachine.Spec.CustomProperty, vm.CustomProperty) {
		return r.setVMProperties(ctx, scvmmMachine)
	}

	// Wait for machine to get running state
	if vm.Status != "Running" {
		log.V(1).Info("Not running, Requeue")
		return r.patchReasonCondition(ctx, scvmmMachine, 15, nil, VmRunning, "", "")
	}
	return r.getVMInfo(ctx, scvmmMachine, vm)
}

func (r *ScvmmMachineReconciler) getVM(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine) (VMResult, error) {
	log := ctrl.LoggerFrom(ctx)
	if scvmmMachine.Spec.Id == "" {
		return VMResult{}, nil
	}
	log.V(1).Info("Running GetVM", "Id", scvmmMachine.Spec.Id)
	vm, err := sendWinrmCommand(log, scvmmMachine.Spec.ProviderRef, "GetVM -Id '%s'",
		escapeSingleQuotes(scvmmMachine.Spec.Id))
	if err != nil {
		r.recorder.Eventf(scvmmMachine, corev1.EventTypeWarning, "GetVM", "%v", err)
		return VMResult{}, errors.Wrap(err, "failed to get vm")
	}
	if vm.Id == "" {
		return vm, nil
	}
	if vm.Id != scvmmMachine.Spec.Id {
		// Sanity check
		return VMResult{}, fmt.Errorf("GetVM returned VM with different ID (%s <> %s)", vm.Id, scvmmMachine.Spec.Id)
	}
	if scvmmMachine.Spec.ProviderID == "" {
		scvmmMachine.Spec.ProviderID = "scvmm://" + string(scvmmMachine.UID)
	}
	if vm.Status == "Running" {
		scvmmMachine.Status.Initialization.Provisioned = true
	}
	scvmmMachine.Status.VMStatus = vm.Status
	scvmmMachine.Status.BiosGuid = vm.BiosGuid
	scvmmMachine.Status.CreationTime = vm.CreationTime
	scvmmMachine.Status.ModifiedTime = vm.ModifiedTime
	return vm, nil
}

func (r *ScvmmMachineReconciler) getVMIDsByName(ctx context.Context, providerRef *infrav1.ScvmmProviderReference, VMName string) ([]string, error) {
	log := ctrl.LoggerFrom(ctx)
	result, err := sendWinrmCommandWithErrorResult[VMIDsResult](log, providerRef, "GetVMIDsByName -VMName '%s'", escapeSingleQuotes(VMName))
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get VMIDs by name %s", VMName)
	}
	return result.VMIDs, nil
}

// Text put in the VM description at creation, to recognize VMs created for a ScvmmMachine.
// The name is only there for people looking at SCVMM, lookups use ownerMarker.
func ownerTag(scvmmMachine *infrav1.ScvmmMachine) string {
	if scvmmMachine.UID == "" {
		return ""
	}
	name := scvmmMachine.Name
	if scvmmMachine.Namespace != "" {
		name = scvmmMachine.Namespace + "/" + name
	}
	return "[capi-scvmm: " + name + " " + ownerMarker(scvmmMachine)
}

// The end of the owner tag, identifies the ScvmmMachine regardless of the name in front of it
func ownerMarker(scvmmMachine *infrav1.ScvmmMachine) string {
	if scvmmMachine.UID == "" {
		return ""
	}
	return "uid:" + string(scvmmMachine.UID) + "]"
}

func vmDescription(scvmmMachine *infrav1.ScvmmMachine) string {
	description := ""
	if scvmmMachine.Spec.VMOptions != nil {
		description = scvmmMachine.Spec.VMOptions.Description
	}
	tag := ownerTag(scvmmMachine)
	if tag == "" {
		return description
	}
	if description == "" {
		return tag
	}
	if strings.Contains(description, ownerMarker(scvmmMachine)) {
		return description
	}
	// Own line below the existing text, CRLF because SCVMM shows the description in a Windows text box
	return description + "\r\n" + tag
}

// Look in SCVMM for a VM that was created for this ScvmmMachine. Returns an empty result if there is none.
func (r *ScvmmMachineReconciler) findOwnedVM(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine) (VMResult, error) {
	log := ctrl.LoggerFrom(ctx)
	marker := ownerMarker(scvmmMachine)
	if marker == "" {
		return VMResult{}, nil
	}
	vm, err := sendWinrmCommand(log, scvmmMachine.Spec.ProviderRef, "FindVMByOwner -VMName '%s' -Marker '%s'",
		escapeSingleQuotes(scvmmMachine.Spec.VMName),
		escapeSingleQuotes(marker))
	if err != nil {
		return VMResult{}, errors.Wrap(err, "failed to find existing vm")
	}
	return vm, nil
}

// Remember the VM that SCVMM returned in the machine
func recordVM(scvmmMachine *infrav1.ScvmmMachine, vm VMResult) {
	if scvmmMachine.Spec.ProviderID == "" {
		scvmmMachine.Spec.ProviderID = "scvmm://" + string(scvmmMachine.UID)
	}
	scvmmMachine.Spec.Id = vm.Id
	scvmmMachine.Status.VMStatus = vm.Status
	scvmmMachine.Status.BiosGuid = vm.BiosGuid
	scvmmMachine.Status.CreationTime = vm.CreationTime
	scvmmMachine.Status.ModifiedTime = vm.ModifiedTime
}

func (r *ScvmmMachineReconciler) setVMName(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine) (ctrl.Result, error) {
	spec := scvmmMachine.Spec
	vmName := spec.VMName
	if spec.VMNameFromPool != nil {
		vmName, err := r.generateVMName(ctx, scvmmMachine)
		if err != nil {
			return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "Failed generate vmname")
		}
		// Sanity check. Under no circumstances should we should use a VMName that already exists. generateVMName should have avoided it, but make sure.
		vmIdsByName, err := r.getVMIDsByName(ctx, spec.ProviderRef, vmName)
		if err != nil {
			return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "Failed to check if VMName already exists in SCVMM")
		}
		if len(vmIdsByName) > 0 {
			return r.patchReasonCondition(ctx, scvmmMachine, 0, nil, VmCreated, VmFailedReason, "VMName already exists in SCVMM, cannot use it; VMName: '%s', VMIDs: '%s'", vmName, strings.Join(vmIdsByName, ", "))
		}
		scvmmMachine.Spec.VMName = vmName
		return r.patchReasonCondition(ctx, scvmmMachine, 0, nil, VmCreated, VmCreatingReason, "Set VMName %s", vmName)
	} else {
		scvmmMachine.Spec.VMName = scvmmMachine.Name
		return r.patchReasonCondition(ctx, scvmmMachine, 0, nil, VmCreated, VmCreatingReason, "Set VMName %s", vmName)
	}
}

func (r *ScvmmMachineReconciler) createVM(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine, ciPath string) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	spec := scvmmMachine.Spec
	vmName := spec.VMName
	diskjson, err := makeDisksJSON(spec.Disks)
	if err != nil {
		return r.patchReasonCondition(ctx, scvmmMachine, 0, errors.Wrap(err, "Failed to serialize disks"), VmCreated, VmFailedReason, "Failed to create vm")
	}
	options := infrav1.VmOptions{}
	if spec.VMOptions != nil {
		options = *spec.VMOptions
	}
	options.Description = vmDescription(scvmmMachine)
	optionsjson, err := json.Marshal(options)
	if err != nil {
		return r.patchReasonCondition(ctx, scvmmMachine, 0, errors.Wrap(err, "Failed to serialize vmoptions"), VmCreated, VmFailedReason, "Failed to create vm")
	}
	networkjson, err := json.Marshal(spec.Networking.Devices)
	if err != nil {
		return r.patchReasonCondition(ctx, scvmmMachine, 0, errors.Wrap(err, "Failed to serialize networking"), VmCreated, VmFailedReason, "Failed to create vm")
	}
	fcjson, err := json.Marshal(spec.FibreChannel)
	if err != nil {
		return r.patchReasonCondition(ctx, scvmmMachine, 0, errors.Wrap(err, "Failed to serialize fibrechannel"), VmCreated, VmFailedReason, "Failed to create vm")
	}
	memoryFixed := int64(-1)
	memoryMin := int64(-1)
	memoryMax := int64(-1)
	memoryBuffer := -1
	if spec.Memory != nil {
		memoryFixed = spec.Memory.Value() / 1024 / 1024
	}
	if spec.DynamicMemory != nil {
		if spec.DynamicMemory.Minimum != nil {
			memoryMin = spec.DynamicMemory.Minimum.Value() / 1024 / 1024
		}
		if spec.DynamicMemory.Maximum != nil {
			memoryMax = spec.DynamicMemory.Maximum.Value() / 1024 / 1024
		}
		if spec.DynamicMemory.BufferPercentage != nil {
			memoryBuffer = *spec.DynamicMemory.BufferPercentage
		}
	}
	vm, err := sendWinrmCommand(log, spec.ProviderRef, "CreateVM -Cloud '%s' -HostGroup '%s' -VMName '%s' -VMTemplate '%s' -Memory %d -MemoryMin %d -MemoryMax %d -MemoryBuffer %d -CPUCount %d -Disks '%s' -NetworkDevices '%s' -FibreChannel '%s' -HardwareProfile '%s' -OperatingSystem '%s' -AvailabilitySet '%s' -VMOptions '%s' -CIPath '%s'",
		escapeSingleQuotes(spec.Cloud),
		escapeSingleQuotes(spec.HostGroup),
		escapeSingleQuotes(vmName),
		escapeSingleQuotes(spec.VMTemplate),
		memoryFixed,
		memoryMin,
		memoryMax,
		memoryBuffer,
		spec.CPUCount,
		escapeSingleQuotes(string(diskjson)),
		escapeSingleQuotes(string(networkjson)),
		escapeSingleQuotes(string(fcjson)),
		escapeSingleQuotes(spec.HardwareProfile),
		escapeSingleQuotes(spec.OperatingSystem),
		escapeSingleQuotes(spec.AvailabilitySet),
		escapeSingleQuotes(string(optionsjson)),
		escapeSingleQuotes(ciPath),
	)
	if err != nil {
		return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "Failed to create vm")
	}

	log.V(1).Info("Fill in status")
	scvmmMachine.Spec.VMName = vmName
	recordVM(scvmmMachine, vm)
	return r.patchReasonCondition(ctx, scvmmMachine, 10, nil, VmCreated, VmCreatingReason, "Creating VM %s", vmName)
}

func (r *ScvmmMachineReconciler) setVMProperties(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	custompropertyjson, err := json.Marshal(scvmmMachine.Spec.CustomProperty)
	var optionsjson []byte
	if err == nil {
		optionsjson, err = json.Marshal(scvmmMachine.Spec.VMOptions)
	}
	if err == nil {
		_, err = sendWinrmCommand(log, scvmmMachine.Spec.ProviderRef, "SetVMProperties -ID '%s' -CustomProperty '%s' -Tag '%s' -VMOptions '%s'",
			escapeSingleQuotes(scvmmMachine.Spec.Id),
			escapeSingleQuotes(string(custompropertyjson)),
			escapeSingleQuotes(scvmmMachine.Spec.Tag),
			escapeSingleQuotes(string(optionsjson)),
		)
	}
	if err != nil {
		return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "Failed to set vm properties")
	}
	return r.patchReasonCondition(ctx, scvmmMachine, 10, nil, VmCreated, VmUpdatingPropertiesReason, "Setting properties")
}

func vmNeedsCloudInit(ciPath string, scvmmMachine *infrav1.ScvmmMachine, vm VMResult) bool {
	// If there is an empty bootstrap section, don't add an iso
	if scvmmMachine.Spec.Bootstrap != nil {
		if scvmmMachine.Spec.Bootstrap.DataSecretName == nil {
			return false
		}
	}
	if ciPath == "" {
		for _, nw := range scvmmMachine.Spec.Networking.Devices {
			// If any network setup is partial, don't pre-add cloud-init
			if nw.IPAddresses == nil && !nw.HypervIntegration {
				return false
			}
		}
		return true
	}
	ciBase := baseName(ciPath)
	for _, iso := range vm.ISOs {
		if iso.Filename == ciBase {
			return false
		}
	}
	for _, vhd := range vm.VirtualDisks {
		if vhd.Filename == ciBase {
			return false
		}
	}
	return true
}

func (r *ScvmmMachineReconciler) addVMSpec(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine) error {
	log := ctrl.LoggerFrom(ctx)
	newspec, err := sendWinrmSpecCommand(log, scvmmMachine.Spec.ProviderRef, "AddVMSpec", scvmmMachine)
	if err != nil {
		return err
	}
	log.V(1).Info("AddVMSpec result", "newspec", newspec)
	if newspec.CopyNonZeroTo(&scvmmMachine.Spec) {
		if err := patchScvmmMachine(ctx, scvmmMachine); err != nil {
			log.Error(err, "Failed to patch scvmmMachine", "scvmmmachine", scvmmMachine)
			return err
		}
	}
	return nil
}

func vmDiskByLun(vm VMResult, lun int) *VMResultDisk {
	for _, d := range vm.VirtualDisks {
		if d.LUN == int64(lun) {
			return &d
		}
	}
	return nil
}

// Check if there are persistent disks that haven't been assigned yet and claim if possible
func (r *ScvmmMachineReconciler) vmClaimPersistentDisks(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine) error {
	// Make sure not to re-claim disks already assigned
	// because it may happen that the ownerreference is set but then
	// the update fails, so it needs to regard disks owned by this machine
	// but not assigned to the disk array as eligible
	seen := map[infrav1.ScvmmPersistentDiskReference]bool{}
	for _, d := range scvmmMachine.Spec.Disks {
		if d.PersistentDisk != nil && d.PersistentDisk.Disk != nil {
			seen[*d.PersistentDisk.Disk] = true
		}
	}
	// Check for persistentdisk references that are not filled
	for i, d := range scvmmMachine.Spec.Disks {
		if d.PersistentDisk != nil {
			var err error
			pd := &infrav1.ScvmmPersistentDisk{}
			if d.PersistentDisk.Disk == nil {
				pd, err = r.claimPersistentDisk(ctx, d.PersistentDisk, scvmmMachine, seen)
				if err != nil {
					return err
				}
			} else {
				pdName := client.ObjectKey{Namespace: scvmmMachine.Namespace, Name: d.PersistentDisk.Disk.Name}
				if err := r.Get(ctx, pdName, pd); err != nil {
					return err
				}
			}
			if pd != nil {
				scvmmMachine.Spec.Disks[i].PersistentDisk.Disk = &infrav1.ScvmmPersistentDiskReference{
					Name:     pd.Name,
					Path:     pd.Spec.Path,
					Filename: pd.Spec.Filename,
					VMHost:   pd.Spec.VMHost,
				}
				scvmmMachine.Spec.Disks[i].Size = &pd.Spec.Size
				scvmmMachine.Spec.Disks[i].Dynamic = pd.Spec.Dynamic
			}
		}
	}
	return nil
}

func scvmmPersistentDiskPoolOwnerReference(pool *infrav1.ScvmmPersistentDiskPool) metav1.OwnerReference {
	controller := true
	return metav1.OwnerReference{
		APIVersion: infrav1.GroupVersion.String(),
		Kind:       "ScvmmPersistentDiskPool",
		Name:       pool.Name,
		UID:        pool.UID,
		Controller: &controller,
	}
}

func scvmmMachineOwnerReference(scvmmMachine *infrav1.ScvmmMachine, controller bool) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: infrav1.GroupVersion.String(),
		Kind:       "ScvmmMachine",
		Name:       scvmmMachine.Name,
		UID:        scvmmMachine.UID,
		Controller: &controller,
	}
}

// Claim ownership of a persistentdisk, or create one if none is available and there is room
func (r *ScvmmMachineReconciler) claimPersistentDisk(ctx context.Context, pd *infrav1.VmPersistentDisk, scvmmMachine *infrav1.ScvmmMachine, seen map[infrav1.ScvmmPersistentDiskReference]bool) (*infrav1.ScvmmPersistentDisk, error) {
	log := ctrl.LoggerFrom(ctx)
	poolName := client.ObjectKey{Namespace: scvmmMachine.Namespace, Name: pd.Pool.Name}
	log.V(1).Info("Fetching ScvmmPersistentDiskPool", "pool", poolName)
	pool := &infrav1.ScvmmPersistentDiskPool{}
	if err := r.Get(ctx, poolName, pool); err != nil {
		return nil, err
	}
	selector, err := metav1.LabelSelectorAsSelector(&pool.Spec.Selector)
	if err != nil {
		return nil, err
	}
	diskList := infrav1.ScvmmPersistentDiskList{}
	if err := r.List(ctx, &diskList, client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, err
	}
	// Calculate the index from the postfix
	// Assume that the postfix is '-%d'
	for i, disk := range diskList.Items {
		pfIdx := strings.LastIndex(disk.Name, "-")
		if pfIdx >= 0 {
			idx, err := strconv.ParseInt(disk.Name[pfIdx+1:], 10, 64)
			if err == nil {
				diskList.Items[i].Index = idx
			}
		}
	}
	// Sort the items so it will find the lowest number first
	sort.Slice(diskList.Items, func(a, b int) bool {
		return diskList.Items[a].Index < diskList.Items[b].Index
	})
	owner := scvmmMachineOwnerReference(scvmmMachine, false)
	lowestFree := int64(1)
	for _, disk := range diskList.Items {
		// This works because the items are sorted by Index
		if lowestFree == disk.Index {
			lowestFree++
		}
		// Ignore disks that are being deleted
		if !disk.DeletionTimestamp.IsZero() {
			continue
		}
		// Ignore disks that are out of range
		if pool.Spec.MaxDisks > 0 && disk.Index > pool.Spec.MaxDisks {
			continue
		}
		owned := false
		for _, oref := range disk.OwnerReferences {
			if oref.APIVersion == owner.APIVersion && oref.Kind == owner.Kind {
				if oref.UID != owner.UID || seen[infrav1.ScvmmPersistentDiskReference{Name: disk.Name}] {
					owned = true
				}
			}
		}
		if !owned {
			claim := &disk
			claim.SetOwnerReferences(util.EnsureOwnerRef(claim.OwnerReferences, owner))
			controllerutil.AddFinalizer(claim, PersistentDiskFinalizer)
			if scvmmMachine.Spec.ProviderRef != nil {
				claim.Spec.ProviderRef = scvmmMachine.Spec.ProviderRef
			}
			log.V(1).Info("Claiming persistentdisk", "persistentDisk", claim)
			if err := r.Update(ctx, claim); err != nil {
				return nil, fmt.Errorf("Failed to claim persistent disk %s: %w", claim.Name, err)
			}
			return claim, nil
		}
	}
	// Start count from 1, so if greater than maxdisks there are no slots available
	if pool.Spec.MaxDisks > 0 && lowestFree > pool.Spec.MaxDisks {
		log.Info("no persistent disks available in pool, skipping", "pool", poolName)
		return nil, nil
	}
	claim := &infrav1.ScvmmPersistentDisk{}
	claim.Name = fmt.Sprintf("%s-%d", pool.Name, lowestFree)
	claim.Namespace = scvmmMachine.Namespace
	claim.Labels = pool.Spec.Template.ObjectMeta.Labels
	claim.Annotations = pool.Spec.Template.ObjectMeta.Annotations
	pool.Spec.Template.Spec.DeepCopyInto(&claim.Spec)
	if scvmmMachine.Spec.ProviderRef != nil {
		claim.Spec.ProviderRef = scvmmMachine.Spec.ProviderRef
	}
	if claim.Spec.Filename == "" {
		claim.Spec.Filename = pool.Name + "-%d"
	}
	claim.Spec.Filename = fmt.Sprintf(claim.Spec.Filename, lowestFree)
	claim.OwnerReferences = []metav1.OwnerReference{
		scvmmPersistentDiskPoolOwnerReference(pool),
		owner,
	}
	controllerutil.AddFinalizer(claim, PersistentDiskFinalizer)
	log.V(1).Info("Creating persistentDisk", "persistentDisk", claim)
	if err := r.Create(ctx, claim); err != nil {
		return nil, fmt.Errorf("Failed to create persistent disk %s: %w", claim.Name, err)
	}
	return claim, nil
}

// Update scvmmpersistentdisk resources with path and such
func (r *ScvmmMachineReconciler) vmUpdatePersistentDisks(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine, vm VMResult) error {
	// Check for persistentdisk references that are not filled
	for i, d := range scvmmMachine.Spec.Disks {
		if d.PersistentDisk != nil && d.PersistentDisk.Disk != nil {
			vd := vmDiskByLun(vm, i)
			if vd != nil {
				pd := &infrav1.ScvmmPersistentDisk{}
				pdName := client.ObjectKey{
					Namespace: scvmmMachine.Namespace,
					Name:      d.PersistentDisk.Disk.Name,
				}
				if err := r.Get(ctx, pdName, pd); err != nil {
					return err
				}
				if pd.Spec.VMHost != vd.VMHost || pd.Spec.Path != vd.Path || pd.Spec.Filename != vd.Filename {
					pd.Spec.VMHost = vd.VMHost
					pd.Spec.Path = vd.Path
					pd.Spec.Filename = vd.Filename
					if err := r.Update(ctx, pd); err != nil {
						return err
					}
				}
				if vd.Size != 0 && (pd.Status.Size == nil || pd.Status.Size.Value() != vd.Size) {
					pd.Status.Size = resource.NewQuantity(vd.Size, resource.BinarySI)
					if err := r.Status().Update(ctx, pd); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func winPathSplit(path string) (string, string) {
	idx := strings.LastIndex(path, "\\")
	if idx < 0 {
		return "", path
	}
	return path[:idx], path[idx+1:]
}

func vmNeedsExpandDisks(scvmmMachine *infrav1.ScvmmMachine, vm VMResult) bool {
	for i, d := range scvmmMachine.Spec.Disks {
		vd := vmDiskByLun(vm, i)
		if vd != nil {
			// For rounding errors
			if d.Size != nil && vd.MaximumSize < (d.Size.Value()-1024*1024) {
				return true
			}
			if d.IOPSMaximum != nil && d.IOPSMaximum.Value() != vd.IOPSMaximum {
				return true
			}
		} else {
			if d.PersistentDisk == nil || d.PersistentDisk.Disk != nil {
				return true
			}
		}
	}
	return false
}

// Check if the vm has VirtualNetworkAdapters that need to have a staticippool set
// (Assume this is the case when the spec has a static ip pool
// but the networkdevice doesn't have an IP address set)
func vmNeedsStaticAddresses(scvmmMachine *infrav1.ScvmmMachine, vm VMResult) bool {
	for devIdx, vmDevice := range vm.NetworkAdapters {
		if devIdx < len(scvmmMachine.Spec.Networking.Devices) {
			device := scvmmMachine.Spec.Networking.Devices[devIdx]
			if len(device.StaticIPAddressPools) > 0 && len(vmDevice.IPv4Addresses) == 0 {
				return true
			}
		}
	}
	return false
}

func (r *ScvmmMachineReconciler) expandDisks(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	diskjson, err := makeDisksJSON(scvmmMachine.Spec.Disks)
	var vm VMResult
	if err == nil {
		vm, err = sendWinrmCommand(log, scvmmMachine.Spec.ProviderRef, "ExpandVMDisks -ID '%s' -Disks '%s'",
			escapeSingleQuotes(scvmmMachine.Spec.Id),
			escapeSingleQuotes(string(diskjson)))
	}
	if err != nil {
		return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "Failed to expand disks")
	}
	scvmmMachine.Status.VMStatus = vm.Status
	scvmmMachine.Status.BiosGuid = vm.BiosGuid
	scvmmMachine.Status.CreationTime = vm.CreationTime
	scvmmMachine.Status.ModifiedTime = vm.ModifiedTime
	return r.patchReasonCondition(ctx, scvmmMachine, 10, nil, VmCreated, VmUpdatingDisksReason, "Updating Disks")
}

func (r *ScvmmMachineReconciler) setStaticAddresses(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	networkjson, err := json.Marshal(scvmmMachine.Spec.Networking.Devices)
	var vm VMResult
	if err == nil {
		vm, err = sendWinrmCommand(log, scvmmMachine.Spec.ProviderRef, "SetVMNetwork -ID '%s' -NetworkDevices '%s'",
			escapeSingleQuotes(scvmmMachine.Spec.Id),
			escapeSingleQuotes(string(networkjson)))
	}
	if err != nil {
		return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "Failed to set static network ips")
	}
	scvmmMachine.Status.VMStatus = vm.Status
	scvmmMachine.Status.BiosGuid = vm.BiosGuid
	scvmmMachine.Status.CreationTime = vm.CreationTime
	scvmmMachine.Status.ModifiedTime = vm.ModifiedTime
	for devIdx, vmDevice := range vm.NetworkAdapters {
		if devIdx < len(scvmmMachine.Spec.Networking.Devices) {
			device := scvmmMachine.Spec.Networking.Devices[devIdx]
			addresses := make([]string, len(vmDevice.IPv4Addresses))
			if len(vmDevice.IPv4PrefixLengths) < len(vmDevice.IPv4Addresses) {
				err := fmt.Errorf("GetVM returned fewer subnets than addresses")
				log.Error(err, "Failed to check static ipaddresses", "networkadapters", vm.NetworkAdapters)
				return ctrl.Result{}, err
			}
			for adIdx, address := range vmDevice.IPv4Addresses {
				addresses[adIdx] = fmt.Sprintf("%s/%d", address, vmDevice.IPv4PrefixLengths[adIdx])
			}

			if !reflect.DeepEqual(device.IPAddresses, addresses) {
				scvmmMachine.Spec.Networking.Devices[devIdx].IPAddresses = addresses
			}
			if len(vmDevice.DefaultIPGateways) > 0 {
				gateway := vmDevice.DefaultIPGateways[0]
				if gateway != device.Gateway {
					scvmmMachine.Spec.Networking.Devices[devIdx].Gateway = gateway
				}
			}
		}
	}

	return r.patchReasonCondition(ctx, scvmmMachine, 10, nil, VmCreated, VmUpdatingNetworkReason, "Setting Static Network")
}

func (r *ScvmmMachineReconciler) addCloudInitToVM(ctx context.Context, cluster *clusterv1.Cluster, machine *clusterv1.Machine, provider *infrav1.ScvmmProviderSpec, scvmmMachine *infrav1.ScvmmMachine, vm VMResult, ciPath string) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	var bootstrapData, metaData, networkConfig []byte
	var err error
	deviceFunction, ok := cloudInitDeviceTypeFunctions[provider.CloudInit.DeviceType]
	if !ok {
		log.Error(err, "Unknown devicetype "+provider.CloudInit.DeviceType)
		return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, WaitingForBootstrapDataReason, "Unknown devicetype %s", provider.CloudInit.DeviceType)
	}
	dataSecretName := ""
	dataSecretNamespace := ""
	if scvmmMachine.Spec.Bootstrap != nil {
		if scvmmMachine.Spec.Bootstrap.DataSecretName == nil {
			// Sanity check
			return ctrl.Result{}, fmt.Errorf("No bootstrap secret, CANTHAPPEN")
		}
		dataSecretName = *scvmmMachine.Spec.Bootstrap.DataSecretName
		dataSecretNamespace = scvmmMachine.Namespace
	} else if machine != nil {
		if machine.Spec.Bootstrap.DataSecretName == nil {
			if !util.IsControlPlaneMachine(machine) &&
				(cluster.Status.Initialization.ControlPlaneInitialized == nil ||
					*cluster.Status.Initialization.ControlPlaneInitialized == false) {
				log.Info("Waiting for the control plane to be initialized")
				return r.patchReasonCondition(ctx, scvmmMachine, 0, nil, VmCreated, WaitingForControlPlaneAvailableReason, "")
			}
			log.Info("Waiting for the Bootstrap provider controller to set bootstrap data")
			return r.patchReasonCondition(ctx, scvmmMachine, 0, nil, VmCreated, WaitingForBootstrapDataReason, "")
		}
		dataSecretName = *machine.Spec.Bootstrap.DataSecretName
		dataSecretNamespace = machine.Namespace
	} else {
		// Sanity check
		return ctrl.Result{}, fmt.Errorf("No machine and no bootstrap data, CANTHAPPEN")
	}

	log.V(1).Info("Get bootstrap data")
	bootstrapData, err = r.getBootstrapData(ctx, dataSecretName, dataSecretNamespace)
	if err != nil {
		log.Error(err, "failed to get bootstrap data")
		return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, WaitingForBootstrapDataReason, "Failed to get bootstrap data")
	}
	log.V(1).Info("Create cloudinit")
	if err := writeCloudInit(log, scvmmMachine, provider, string(scvmmMachine.UID), ciPath, bootstrapData, metaData, networkConfig); err != nil {
		log.Error(err, "failed to create cloud init")
		return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, WaitingForBootstrapDataReason, "Failed to create cloud init data")
	}
	if vm.VMId == "" {
		return ctrl.Result{}, nil
	}
	conditions.Set(scvmmMachine, metav1.Condition{
		Status:  metav1.ConditionFalse,
		Type:    VmRunning,
		Reason:  VmStartingReason,
		Message: "VM Starting",
	})
	if err := patchScvmmMachine(ctx, scvmmMachine); err != nil {
		log.Error(err, "Failed to patch scvmmMachine", "scvmmmachine", scvmmMachine)
		return ctrl.Result{}, err
	}

	vm, err = sendWinrmCommand(log, scvmmMachine.Spec.ProviderRef, deviceFunction+" -ID '%s' -CIPath '%s' -DeviceType '%s'",
		escapeSingleQuotes(scvmmMachine.Spec.Id),
		escapeSingleQuotes(ciPath),
		escapeSingleQuotes(provider.CloudInit.DeviceType))
	if err != nil {
		return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, WaitingForBootstrapDataReason, "Failed to add iso to vm")
	}
	return r.patchReasonCondition(ctx, scvmmMachine, 10, nil, VmCreated, VmUpdatingCloudInitReason, "Adding cloud-init to VM %s", vm.Name)
}

func (r *ScvmmMachineReconciler) startVM(ctx context.Context, provider *infrav1.ScvmmProviderSpec, scvmmMachine *infrav1.ScvmmMachine) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	// Before starting the VM, make sure there's only one VM with this name.
	// This was already checked in namepool and before createVM, but since one might have multiple controllers, check again.
	vmIdsByName, errDupCheck := r.getVMIDsByName(ctx, scvmmMachine.Spec.ProviderRef, scvmmMachine.Spec.VMName)
	if errDupCheck != nil {
		return r.patchReasonCondition(ctx, scvmmMachine, 0, errDupCheck, VmCreated, VmFailedReason, "Failed to check if VMName already exists in SCVMM before start")
	}
	if len(vmIdsByName) > 1 {
		return r.patchReasonCondition(ctx, scvmmMachine, 0, nil, VmCreated, VmFailedReason, "VMName already exists in SCVMM before start, cannot use it; VMName: '%s', VMIDs: '%s', expected ID: '%s'", scvmmMachine.Spec.VMName, strings.Join(vmIdsByName, ", "), scvmmMachine.Spec.Id)
	}
	var err error
	vm, err := sendWinrmCommand(log, scvmmMachine.Spec.ProviderRef, "StartVM -ID '%s'",
		escapeSingleQuotes(scvmmMachine.Spec.Id))
	if err != nil {
		return ctrl.Result{}, errors.Wrap(err, "Failed to start vm")
	}
	scvmmMachine.Status.VMStatus = vm.Status
	return r.patchReasonCondition(ctx, scvmmMachine, 10, nil, VmCreated, VmStartingReason, "Powering on %s", vm.Name)
}

func (r *ScvmmMachineReconciler) getVMInfo(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine, vm VMResult) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	if vm.IPv4Addresses != nil {
		scvmmMachine.Status.Addresses = make([]clusterv1.MachineAddress, len(vm.IPv4Addresses))
		for i := range vm.IPv4Addresses {
			scvmmMachine.Status.Addresses[i] = clusterv1.MachineAddress{
				Type:    clusterv1.MachineInternalIP,
				Address: vm.IPv4Addresses[i],
			}
		}
	}
	if vm.Hostname != "" {
		scvmmMachine.Status.Hostname = vm.Hostname
	}
	log.V(1).Info("Running, set status true")
	scvmmMachine.Status.Initialization.Provisioned = true
	scvmmMachine.Status.Backoff = nil
	conditions.Set(scvmmMachine, metav1.Condition{
		Status:  metav1.ConditionTrue,
		Type:    VmRunning,
		Reason:  VmRunning,
		Message: "VM Running",
	})
	if err := patchScvmmMachine(ctx, scvmmMachine); err != nil {
		log.Error(err, "Failed to patch scvmmMachine", "scvmmmachine", scvmmMachine)
		return ctrl.Result{}, err
	}
	if vm.IPv4Addresses == nil || vm.Hostname == "" {
		vm, err := sendWinrmCommand(log, scvmmMachine.Spec.ProviderRef, "ReadVM -ID '%s'",
			escapeSingleQuotes(scvmmMachine.Spec.Id))
		if err != nil {
			return ctrl.Result{}, errors.Wrap(err, "Failed to read vm")
		}
		log.Info("Reading vm IP addresses, reschedule after 60 seconds")
		r.recorder.Eventf(scvmmMachine, corev1.EventTypeNormal, VmRunningReason, "Waiting for IP of %s", vm.Name)
		return ctrl.Result{RequeueAfter: time.Second * 60}, nil
	}
	r.recorder.Eventf(scvmmMachine, corev1.EventTypeNormal, VmRunningReason, "VM %s up and running", vm.Name)
	log.V(1).Info("Done")
	return ctrl.Result{}, nil
}

// Check if there are persistent disks attached to the vm
func vmHasPersistentDisks(scvmmMachine *infrav1.ScvmmMachine) bool {
	for _, d := range scvmmMachine.Spec.Disks {
		if d.PersistentDisk != nil && d.PersistentDisk.Disk != nil {
			return true
		}
	}
	return false
}

func (r *ScvmmMachineReconciler) removePersistentDisks(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	vm, err := r.getVM(ctx, scvmmMachine)
	if err != nil {
		return ctrl.Result{}, err
	}
	for i, d := range scvmmMachine.Spec.Disks {
		if d.PersistentDisk != nil && d.PersistentDisk.Disk != nil {
			pd := &infrav1.ScvmmPersistentDisk{}
			pdName := client.ObjectKey{
				Namespace: scvmmMachine.Namespace,
				Name:      d.PersistentDisk.Disk.Name,
			}
			if err := r.Get(ctx, pdName, pd); err != nil {
				return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "failed to get persistent disk %d", i)
			}
			vd := vmDiskByLun(vm, i)
			if vd != nil {
				pd.Spec.VMHost = vd.VMHost
				pd.Spec.Path = vd.Path
				pd.Spec.Filename = vd.Filename
				if err := r.Update(ctx, pd); err != nil {
					return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "failed to update persistent disk %d", i)
				}
				if vd.Size != 0 {
					pd.Status.Size = resource.NewQuantity(vd.Size, resource.BinarySI)
					if err := r.Status().Update(ctx, pd); err != nil {
						return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "failed to update persistent disk %d", i)
					}
				}
				// Only run job when running or powered off
				if vm.Status != "Running" && vm.Status != "PowerOff" {
					log.V(1).Info("Busy or failed, Requeue")
					return r.patchReasonCondition(ctx, scvmmMachine, 15, nil, VmDeleting, VmDeletingDisksReason, "%s %s", vm.Status, scvmmMachine.Spec.VMName)
				}
				vm, err := sendWinrmCommand(log, scvmmMachine.Spec.ProviderRef, "RemoveDiskFromVM -ID '%s' -LUN '%d'",
					scvmmMachine.Spec.Id, i)
				if err != nil {
					return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "failed to remove persistent disk %d", i)
				}
				log.V(1).Info("Removing disk, requeue after 15 seconds")
				return r.patchReasonCondition(ctx, scvmmMachine, 15, nil, VmDeleting, VmDeletingDisksReason, "%s %s", vm.Status, scvmmMachine.Spec.VMName)
			} else {
				scvmmMachine.Status.VMStatus = vm.Status
				scvmmMachine.Status.CreationTime = vm.CreationTime
				scvmmMachine.Status.ModifiedTime = vm.ModifiedTime
				pd.SetOwnerReferences(util.RemoveOwnerRef(pd.OwnerReferences, scvmmMachineOwnerReference(scvmmMachine, false)))
				if err := r.Update(ctx, pd); err != nil {
					return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "failed to update persistent disk %d", i)
				}
				scvmmMachine.Spec.Disks[i].PersistentDisk.Disk = nil
			}
		}
	}
	log.V(1).Info("No disks to remove, update scvmmMachine and requeue after 1 second")
	return r.patchReasonCondition(ctx, scvmmMachine, 1, nil, VmDeleting, VmDeletingDisksDoneReason, "%s %s", vm.Status, scvmmMachine.Spec.VMName)
}

// Schema to send disk array to powershell scripts
type VmDiskElem struct {
	SizeMB           int64  `json:"sizeMB"`
	VHDisk           string `json:"vhDisk,omitempty"`
	Dynamic          bool   `json:"dynamic"`
	VolumeType       string `json:"volumeType,omitempty"`
	StorageQoSPolicy string `json:"storageQoSPolicy,omitempty"`
	IOPSMaximum      int64  `json:"iopsMaximum"`
	Path             string `json:"path,omitempty"`
	Filename         string `json:"filename,omitempty"`
	VMHost           string `json:"vmHost"`
}

func equalStringMap(source, target map[string]string) bool {
	for key, sourcevalue := range source {
		targetvalue, ok := target[key]
		if !ok {
			return false
		}
		if sourcevalue != targetvalue {
			return false
		}
	}
	return true
}

func makeDisksJSON(disks []infrav1.VmDisk) ([]byte, error) {
	diskarr := make([]VmDiskElem, len(disks))
	for i, d := range disks {
		if d.Size == nil {
			diskarr[i].SizeMB = 0
		} else {
			diskarr[i].SizeMB = d.Size.Value() / 1024 / 1024
		}
		diskarr[i].VHDisk = d.VHDisk
		diskarr[i].Dynamic = d.Dynamic
		diskarr[i].VolumeType = d.VolumeType
		diskarr[i].StorageQoSPolicy = d.StorageQoSPolicy
		if d.IOPSMaximum == nil {
			diskarr[i].IOPSMaximum = 0
		} else {
			diskarr[i].IOPSMaximum = d.IOPSMaximum.Value()
		}
		if d.PersistentDisk != nil && d.PersistentDisk.Disk != nil {
			diskarr[i].Path = d.PersistentDisk.Disk.Path
			diskarr[i].Filename = d.PersistentDisk.Disk.Filename
			diskarr[i].VMHost = d.PersistentDisk.Disk.VMHost
		}
	}
	return json.Marshal(diskarr)
}

func (r *ScvmmMachineReconciler) generateVMName(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine) (string, error) {
	// Fetch the instance
	log := ctrl.LoggerFrom(ctx)
	poolName := client.ObjectKey{Namespace: scvmmMachine.Namespace, Name: scvmmMachine.Spec.VMNameFromPool.Name}
	log.V(1).Info("Fetching scvmmnamepool", "namepool", poolName)
	scvmmNamePool := &infrav1.ScvmmNamePool{}
	if err := r.Get(ctx, poolName, scvmmNamePool); err != nil {
		return "", err
	}
	log.V(1).Info("Retrieving vmnames from ScvmmMachines", "namespace", scvmmNamePool.Namespace)
	if scvmmNamePool.Status.VMNameOwners == nil {
		scvmmNamePool.Status.VMNameOwners = make(map[string]string)
	}
	owners := scvmmNamePool.Status.VMNameOwners
	for vmName, owner := range owners {
		if owner == scvmmMachine.Name {
			return vmName, nil
		}
	}
	vmList := &infrav1.ScvmmMachineList{}
	if err := r.List(ctx, vmList, client.InNamespace(scvmmNamePool.Namespace)); err != nil {
		return "", err
	}
	for _, vm := range vmList.Items {
		if vm.Spec.VMName != "" && owners[vm.Spec.VMName] == "" {
			for _, nameRange := range scvmmNamePool.Spec.VMNameRanges {
				if (nameRange.End == "" && nameRange.Start == vm.Spec.VMName) ||
					(nameRange.Start <= vm.Spec.VMName && nameRange.End >= vm.Spec.VMName) {
					owners[vm.Spec.VMName] = vm.Name
					break
				}
			}
		}
	}
	vmName := ""
	counts := &infrav1.ScvmmPoolCounts{}
	for _, nameRange := range scvmmNamePool.Spec.VMNameRanges {
		c := nameRange.Start
		for {
			candidate := c + nameRange.Postfix
			if vmName == "" && owners[candidate] == "" {
				// Found an unused name in the pool; make sure SCVMM doesn't already have a VM with that name.
				vmIdsByName, err := r.getVMIDsByName(ctx, scvmmMachine.Spec.ProviderRef, candidate)
				if err != nil {
					return "", err
				}
				if len(vmIdsByName) != 0 {
					log.V(1).Info("VMName already exists in SCVMM, skipping", "name", candidate, "ids", vmIdsByName)
				} else {
					vmName = candidate
					owners[candidate] = scvmmMachine.Name
					log.V(1).Info("Registering vmname in pool status", "vmnameOwners", scvmmNamePool.Status.VMNameOwners, "namepool", scvmmNamePool, "name", vmName, "owner", scvmmMachine.Name)
				}
			}
			counts.Total++
			if owners[candidate] == "" {
				counts.Free++
			} else {
				counts.Used++
			}
			c = incrementString(c)
			if nameRange.End == "" || c > nameRange.End {
				break
			}
		}
	}

	scvmmNamePool.Status.Counts = counts
	if err := r.Client.Status().Update(ctx, scvmmNamePool); err != nil {
		log.Error(err, "Failed to patch scvmmNamePool", "scvmmnamepool", scvmmNamePool)
		return "", err
	}
	if vmName == "" {
		return "", fmt.Errorf("All vmnames in range %s claimed", poolName.Name)
	}
	return vmName, nil
}

// Increment a string as if it's a number, digits remain digits and letters remain letters.
// Basically increments the last character as either a digit or letter, and rollovers carry
func incrementString(str string) string {
	runes := []rune(str)
carry:
	for i := len(runes) - 1; i >= 0; i-- {
		r := runes[i]
		switch {
		case '0' <= r && r < '9':
			fallthrough
		case 'a' <= r && r < 'z':
			fallthrough
		case 'A' <= r && r < 'Z':
			runes[i] = r + 1
			break carry
		case r == '9':
			runes[i] = '0'
		case r == 'z':
			runes[i] = 'a'
		case r == 'Z':
			runes[i] = 'A'
		}
	}
	return string(runes)
}

func (r *ScvmmMachineReconciler) removeVMNameInPool(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine) error {
	log := ctrl.LoggerFrom(ctx)
	poolName := client.ObjectKey{Namespace: scvmmMachine.Namespace, Name: scvmmMachine.Spec.VMNameFromPool.Name}
	log.V(1).Info("Fetching scvmmnamepool", "namepool", poolName)
	scvmmNamePool := &infrav1.ScvmmNamePool{}
	if err := r.Get(ctx, poolName, scvmmNamePool); err != nil {
		return client.IgnoreNotFound(err)
	}
	vmList := &infrav1.ScvmmMachineList{}
	if err := r.List(ctx, vmList, client.InNamespace(scvmmNamePool.Namespace)); err != nil {
		return err
	}
	// Also remove status vmname entries whose owner is no longer there
	seen := make(map[string]bool)
	for _, vm := range vmList.Items {
		seen[vm.Name] = true
	}
	log.V(1).Info("Removing scvmmmachine from namepool", "namepool", poolName, "owner", scvmmMachine.Name, "names", scvmmNamePool.Status.VMNameOwners)
	vmNameOwners := make(map[string]string)
	for vmName, owner := range scvmmNamePool.Status.VMNameOwners {
		if seen[owner] {
			if owner == scvmmMachine.Name {
				if scvmmNamePool.Status.Counts != nil {
					scvmmNamePool.Status.Counts.Used--
					scvmmNamePool.Status.Counts.Free++
				}
			} else {
				vmNameOwners[vmName] = owner
			}
		}
	}
	scvmmNamePool.Status.VMNameOwners = vmNameOwners
	log.V(1).Info("Patching pool status", "names", scvmmNamePool.Status.VMNameOwners, "namepool", scvmmNamePool)
	if err := r.Client.Status().Update(ctx, scvmmNamePool); err != nil {
		log.Error(err, "Failed to patch scvmmNamePool", "scvmmnamepool", scvmmNamePool)
		return err
	}
	return nil
}

func (r *ScvmmMachineReconciler) reconcileDelete(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx).WithValues("scvmmmachine", scvmmMachine.Name)
	ctx = ctrl.LoggerInto(ctx, log)

	log.V(1).Info("Do delete reconciliation")
	// If there's no finalizer do nothing
	if !controllerutil.ContainsFinalizer(scvmmMachine, MachineFinalizer) {
		return ctrl.Result{}, nil
	}
	if scvmmMachine.Spec.VMName == "" && scvmmMachine.Spec.Id == "" {
		log.V(1).Info("Machine has no vmname set, remove finalizer")
		controllerutil.RemoveFinalizer(scvmmMachine, MachineFinalizer)
		if err := patchScvmmMachine(ctx, scvmmMachine); err != nil {
			log.Error(err, "Failed to patch scvmmMachine", "scvmmmachine", scvmmMachine)
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}
	log.V(1).Info("Set running to false, doing deletion")
	conditions.Set(scvmmMachine, metav1.Condition{
		Status:  metav1.ConditionFalse,
		Type:    VmRunning,
		Reason:  VmDeletingReason,
		Message: "VM Deleting",
	})
	if err := patchScvmmMachine(ctx, scvmmMachine); err != nil {
		return ctrl.Result{}, errors.Wrap(err, "failed to patch ScvmmMachine")
	}

	if vmHasPersistentDisks(scvmmMachine) {
		return r.removePersistentDisks(ctx, scvmmMachine)
	}

	log.Info("Doing removal of ScvmmMachine")

	vm, err := sendWinrmCommand(log, scvmmMachine.Spec.ProviderRef, "RemoveVM -ID '%s'",
		escapeSingleQuotes(scvmmMachine.Spec.Id))
	if err != nil {
		return r.patchReasonCondition(ctx, scvmmMachine, 0, err, VmCreated, VmFailedReason, "Failed to delete VM")
	}
	if vm.Message == "Removed" {
		if scvmmMachine.Spec.VMNameFromPool != nil {
			log.V(1).Info("Remove namepool reference")
			if err := r.removeVMNameInPool(ctx, scvmmMachine); err != nil {
				return r.patchReasonCondition(ctx, scvmmMachine, 5, err, VmDeleting, VmFailedReason, "Failed to remove namepool entry")
			}
		}
		if err := r.deleteIPAddressClaims(ctx, scvmmMachine); err != nil {
			return ctrl.Result{}, err
		}
		log.V(1).Info("Machine is removed, remove finalizer")
		controllerutil.RemoveFinalizer(scvmmMachine, MachineFinalizer)
		if perr := patchScvmmMachine(ctx, scvmmMachine); perr != nil {
			log.Error(perr, "Failed to patch scvmmMachine", "scvmmmachine", scvmmMachine)
			return ctrl.Result{}, perr
		}
		r.recorder.Eventf(scvmmMachine, corev1.EventTypeNormal, VmDeletingReason, "Removed vm %s", scvmmMachine.Spec.VMName)
		return ctrl.Result{}, nil
	} else {
		log.V(1).Info("Set status")
		scvmmMachine.Status.VMStatus = vm.Status
		scvmmMachine.Status.CreationTime = vm.CreationTime
		scvmmMachine.Status.ModifiedTime = vm.ModifiedTime
		return r.patchReasonCondition(ctx, scvmmMachine, 15, nil, VmDeleting, VmDeletingReason, "%s %s", vm.Status, scvmmMachine.Spec.VMName)
	}
}

func (r *ScvmmMachineReconciler) patchReasonCondition(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine, requeue int32, err error, condition string, reason string, message string, messageargs ...interface{}) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	if err != nil {
		if message != "" {
			r.recorder.Eventf(scvmmMachine, corev1.EventTypeWarning, reason, message, messageargs...)
		} else {
			r.recorder.Eventf(scvmmMachine, corev1.EventTypeWarning, reason, "%v", err)
		}
		conditions.Set(scvmmMachine, metav1.Condition{
			Status:  metav1.ConditionFalse,
			Type:    condition,
			Reason:  reason,
			Message: fmt.Sprintf(message, messageargs...),
		})
	} else {
		if message != "" {
			r.recorder.Eventf(scvmmMachine, corev1.EventTypeNormal, reason, message, messageargs...)
		}
		conditions.Set(scvmmMachine, metav1.Condition{
			Status:  metav1.ConditionFalse,
			Type:    condition,
			Reason:  reason,
			Message: fmt.Sprintf(message, messageargs...),
		})
	}

	// Calculate incremental backoff
	if requeue != 0 {
		if reason != "" {
			if scvmmMachine.Status.Backoff == nil || scvmmMachine.Status.Backoff.Reason != reason {
				scvmmMachine.Status.Backoff = &v1alpha1.ScvmmMachineBackoff{
					Reason: reason,
					Try:    0,
					Wait:   0,
				}
			} else {
				scvmmMachine.Status.Backoff.Try += 1
				requeue += 10 * scvmmMachine.Status.Backoff.Try
				if requeue > 600 {
					requeue = 600
				}
			}
			for _, bucket := range []int32{20, 10, 5, 3, 2, 1, 0} {
				if scvmmMachine.Status.Backoff.Try >= bucket {
					scvmmCallTries.WithLabelValues(scvmmMachine.Status.Backoff.Reason, strconv.Itoa(int(bucket))).Inc()
				}
			}
		} else if scvmmMachine.Status.Backoff != nil {
			// Keep the last backoff
			scvmmMachine.Status.Backoff.Wait += 1
			requeue += 10 * scvmmMachine.Status.Backoff.Try
			if requeue > 600 {
				requeue = 600
			}
			scvmmCallWaits.WithLabelValues(scvmmMachine.Status.Backoff.Reason).Inc()
		}
	}

	if perr := patchScvmmMachine(ctx, scvmmMachine); perr != nil {
		log.Error(perr, "Failed to patch scvmmMachine", "scvmmmachine", scvmmMachine)
	}
	if err != nil {
		scriptError := &ScriptError{}
		if !errors.As(err, &scriptError) {
			return ctrl.Result{}, errors.Wrap(err, reason)
		}
		// Requeue script errors after 60 seconds to give scvmm a breather
		if requeue < 60 {
			requeue = 60
		}
	}
	if requeue != 0 {
		// This is absolutely horridly stupid.  You can't multiply a Duration with an integer,
		// so you have to cast it to a "duration" which is not actually a duration as such
		// but just a scalar masquerading as a Duration to make it work.
		//
		// (If it had been done properly, you should not have been able to multiply Duration*Duration,
		//  but only Duration*int or v.v., but I guess that's too difficult gor the go devs...)
		log.Info("Requeue after backoff", "seconds", requeue)
		return ctrl.Result{RequeueAfter: time.Second * time.Duration(requeue)}, nil
	}
	return ctrl.Result{}, nil
}

func patchScvmmMachine(ctx context.Context, scvmmMachine *infrav1.ScvmmMachine) error {
	patchHelper := ctx.Value("patchHelper").(*patch.Helper)
	// Patch the object, ignoring conflicts on the conditions owned by this controller.
	return patchHelper.Patch(
		ctx,
		scvmmMachine,
		patch.WithOwnedConditions{Conditions: []string{
			VmCreated,
			VmRunning,
		}},
	)
}

func (r *ScvmmMachineReconciler) getBootstrapData(ctx context.Context, name, namespace string) ([]byte, error) {
	s := &corev1.Secret{}
	key := client.ObjectKey{Namespace: namespace, Name: name}
	if err := r.Client.Get(ctx, key, s); err != nil {
		return nil, errors.Wrapf(err, "failed to retrieve bootstrap data secret for ScvmmMachine %s/%s", namespace, name)
	}

	value, ok := s.Data["value"]
	if !ok {
		return nil, errors.New("error retrieving bootstrap data: secret value key is missing")
	}

	return value, nil
}

func escapeSingleQuotes(str string) string {
	return strings.Replace(str, `'`, `''`, -1)
}

func escapeSingleQuotesArray(str []string) string {
	var res strings.Builder
	if len(str) == 0 {
		return ""
	}
	res.WriteString("'")
	res.WriteString(strings.Replace(str[0], `'`, `''`, -1))
	for _, s := range str[1:] {
		res.WriteString("','")
		res.WriteString(strings.Replace(s, `'`, `''`, -1))
	}
	res.WriteString("'")
	return res.String()
}

// ScvmmClusterToScvmmMachines is a handler.ToRequestsFunc to be used to enqeue
// requests for reconciliation of ScvmmMachines.
func (r *ScvmmMachineReconciler) ScvmmClusterToScvmmMachines(ctx context.Context, o client.Object) []ctrl.Request {
	result := []ctrl.Request{}
	log := ctrl.LoggerFrom(ctx)
	c, ok := o.(*infrav1.ScvmmCluster)
	if !ok {
		log.Error(errors.Errorf("expected a ScvmmCluster but got a %T", o), "failed to get ScvmmMachine for ScvmmCluster")
		return nil
	}
	log = log.WithValues("ScvmmCluster", c.Name, "Namespace", c.Namespace)

	cluster, err := util.GetOwnerCluster(ctx, r.Client, c.ObjectMeta)
	switch {
	case apierrors.IsNotFound(errors.Cause(err)) || cluster == nil:
		return result
	case err != nil:
		log.Error(err, "failed to get owning cluster")
		return result
	}

	labels := map[string]string{clusterv1.ClusterNameLabel: cluster.Name}
	machineList := &clusterv1.MachineList{}
	if err := r.Client.List(ctx, machineList, client.InNamespace(c.Namespace), client.MatchingLabels(labels)); err != nil {
		log.Error(err, "failed to list ScvmmMachines")
		return nil
	}
	for _, m := range machineList.Items {
		if m.Spec.InfrastructureRef.Name == "" {
			continue
		}
		name := client.ObjectKey{Namespace: m.Namespace, Name: m.Name}
		result = append(result, ctrl.Request{NamespacedName: name})
	}

	return result
}

type ownerOrGenerationChangedPredicate struct {
	predicate.Funcs
	log logr.Logger
}

func (p ownerOrGenerationChangedPredicate) Update(e event.UpdateEvent) bool {
	if e.ObjectOld == nil {
		return true
	}
	if e.ObjectNew == nil {
		return true
	}
	if _, ok := e.ObjectNew.(*infrav1.ScvmmMachine); ok {
		return e.ObjectNew.GetGeneration() != e.ObjectOld.GetGeneration() ||
			!reflect.DeepEqual(e.ObjectNew.GetOwnerReferences(), e.ObjectOld.GetOwnerReferences())
	}
	return true

}

// SetupWithManager sets up the controller with the Manager.
func (r *ScvmmMachineReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, options controller.Options) error {
	metrics.Registry.MustRegister(scvmmCallTries, scvmmCallWaits)
	extraDebug := os.Getenv("EXTRA_DEBUG")
	if extraDebug != "" {
		ExtraDebug = true
	}
	log := ctrl.LoggerFrom(ctx)
	scheme := mgr.GetScheme()
	clusterToScvmmMachines, err := util.ClusterToTypedObjectsMapper(mgr.GetClient(), &infrav1.ScvmmMachineList{}, scheme)
	if err != nil {
		return err
	}
	r.recorder = mgr.GetEventRecorderFor("caps-controller")
	return ctrl.NewControllerManagedBy(mgr).
		For(&infrav1.ScvmmMachine{}).
		WithOptions(options).
		WithEventFilter(predicate.And(
			predicates.ResourceNotPaused(scheme, log),
			ownerOrGenerationChangedPredicate{log: log},
		)).
		Watches(
			&clusterv1.Machine{},
			handler.EnqueueRequestsFromMapFunc(util.MachineToInfrastructureMapFunc(infrav1.GroupVersion.WithKind("ScvmmMachine"))),
		).
		Watches(
			&infrav1.ScvmmCluster{},
			handler.EnqueueRequestsFromMapFunc(r.ScvmmClusterToScvmmMachines),
		).
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(clusterToScvmmMachines),
			builder.WithPredicates(predicates.ClusterUnpausedAndInfrastructureProvisioned(scheme, log)),
		).
		Owns(&ipamv1.IPAddressClaim{}, builder.MatchEveryOwner).
		Complete(r)
}
