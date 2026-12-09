package controllers

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ipamv1 "sigs.k8s.io/cluster-api/api/ipam/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/willemm/cluster-api-provider-scvmm/api/v1alpha1"
)

func testPoolRef(name string) corev1.TypedLocalObjectReference {
	return corev1.TypedLocalObjectReference{
		APIGroup: ptr.To("ipam.cluster.x-k8s.io"),
		Kind:     "InClusterIPPool",
		Name:     name,
	}
}

func newIPAMMachine(pools ...string) *infrav1.ScvmmMachine {
	refs := []corev1.TypedLocalObjectReference{}
	for _, p := range pools {
		refs = append(refs, testPoolRef(p))
	}
	return &infrav1.ScvmmMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "machine-1",
			Namespace: "default",
			UID:       "machine-uid",
			Labels:    map[string]string{clusterv1.ClusterNameLabel: "workload"},
		},
		Spec: infrav1.ScvmmMachineSpec{
			VMName:   "vm01",
			Hostname: "{{ .spec.vmName }}.{{ .spec.networking.domain }}",
			Networking: &infrav1.Networking{
				Domain:  "example.com",
				Devices: []infrav1.NetworkDevice{{DeviceName: "eth0", AddressesFromPools: refs}},
			},
		},
	}
}

func newIPAddress(name, address, gateway string, prefix int32) *ipamv1.IPAddress {
	return &ipamv1.IPAddress{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       ipamv1.IPAddressSpec{Address: address, Gateway: gateway, Prefix: ptr.To(prefix)},
	}
}

func newFulfilledClaim(name, addressName string) *ipamv1.IPAddressClaim {
	return &ipamv1.IPAddressClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Status:     ipamv1.IPAddressClaimStatus{AddressRef: ipamv1.IPAddressReference{Name: addressName}},
	}
}

func TestCreateOrPatchIPAddressClaim(t *testing.T) {
	ctx := context.Background()

	t.Run("creates a claim wired to the machine and the pool", func(t *testing.T) {
		g := NewWithT(t)
		c := newFakeClient()
		machine := newIPAMMachine("pool-a")

		claim, created, err := createOrPatchIPAddressClaim(ctx, c, machine, "machine-1-0-0", testPoolRef("pool-a"))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(created).To(BeTrue())

		got := &ipamv1.IPAddressClaim{}
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), got)).To(Succeed())
		g.Expect(got.Spec.PoolRef.Name).To(Equal("pool-a"))
		g.Expect(got.Spec.PoolRef.Kind).To(Equal("InClusterIPPool"))
		g.Expect(got.Spec.PoolRef.APIGroup).To(Equal("ipam.cluster.x-k8s.io"))
		g.Expect(got.Finalizers).To(ContainElement(IPAddressClaimFinalizer))
		g.Expect(got.Labels).To(HaveKeyWithValue(clusterv1.ClusterNameLabel, "workload"))
		g.Expect(got.Annotations).To(HaveKeyWithValue(HostnameAnnotation, "vm01.example.com"))
		g.Expect(got.Annotations).To(HaveKeyWithValue(DnsZoneAnnotation, "example.com"))
		g.Expect(got.OwnerReferences).To(HaveLen(1))
		g.Expect(got.OwnerReferences[0].Kind).To(Equal("ScvmmMachine"))
		g.Expect(got.OwnerReferences[0].Name).To(Equal("machine-1"))
	})

	t.Run("does not set an empty cluster label", func(t *testing.T) {
		g := NewWithT(t)
		c := newFakeClient()
		machine := newIPAMMachine("pool-a")
		machine.Labels = nil

		claim, _, err := createOrPatchIPAddressClaim(ctx, c, machine, "machine-1-0-0", testPoolRef("pool-a"))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(claim.Labels).NotTo(HaveKey(clusterv1.ClusterNameLabel))
	})

	t.Run("is idempotent", func(t *testing.T) {
		g := NewWithT(t)
		c := newFakeClient()
		machine := newIPAMMachine("pool-a")

		_, created, err := createOrPatchIPAddressClaim(ctx, c, machine, "machine-1-0-0", testPoolRef("pool-a"))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(created).To(BeTrue())

		_, created, err = createOrPatchIPAddressClaim(ctx, c, machine, "machine-1-0-0", testPoolRef("pool-a"))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(created).To(BeFalse())

		list := &ipamv1.IPAddressClaimList{}
		g.Expect(c.List(ctx, list)).To(Succeed())
		g.Expect(list.Items).To(HaveLen(1))
	})

	t.Run("requires a domain", func(t *testing.T) {
		g := NewWithT(t)
		machine := newIPAMMachine("pool-a")
		machine.Spec.Networking.Domain = ""

		_, _, err := createOrPatchIPAddressClaim(ctx, newFakeClient(), machine, "machine-1-0-0", testPoolRef("pool-a"))
		g.Expect(err).To(MatchError(ContainSubstring("networking.Domain")))
	})
}

func TestReconcileIPAddressClaims(t *testing.T) {
	ctx := context.Background()

	t.Run("creates claims and reports that it is waiting", func(t *testing.T) {
		g := NewWithT(t)
		c := newFakeClient()
		r := &ScvmmMachineReconciler{Client: c}
		machine := newIPAMMachine("pool-a")

		g.Expect(r.reconcileIPAddressClaims(ctx, machine)).To(Equal(false))

		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "machine-1-0-0"}, &ipamv1.IPAddressClaim{})).To(Succeed())
		g.Expect(machine.Spec.Networking.Devices[0].IPAddresses).To(BeEmpty())
		cond := conditions.Get(machine, IPAddressClaimed)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(IPAddressClaimsBeingCreatedReason))
	})

	t.Run("fills in addresses and gateway from fulfilled claims", func(t *testing.T) {
		g := NewWithT(t)
		c := newFakeClient(
			newFulfilledClaim("machine-1-0-0", "addr-a"),
			newFulfilledClaim("machine-1-0-1", "addr-b"),
			newIPAddress("addr-a", "10.0.0.5", "10.0.0.1", 24),
			newIPAddress("addr-b", "10.0.0.6", "10.0.0.1", 24),
		)
		r := &ScvmmMachineReconciler{Client: c}
		machine := newIPAMMachine("pool-a", "pool-b")

		g.Expect(r.reconcileIPAddressClaims(ctx, machine)).To(Equal(true))

		dev := machine.Spec.Networking.Devices[0]
		g.Expect(dev.IPAddresses).To(Equal([]string{"10.0.0.5/24", "10.0.0.6/24"}))
		g.Expect(dev.Gateway).To(Equal("10.0.0.1"))
		cond := conditions.Get(machine, IPAddressClaimed)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(hasAllIPAddresses(machine.Spec.Networking)).To(BeTrue())
	})

	t.Run("reports waiting when only some claims are fulfilled", func(t *testing.T) {
		g := NewWithT(t)
		c := newFakeClient(
			newFulfilledClaim("machine-1-0-0", "addr-a"),
			&ipamv1.IPAddressClaim{ObjectMeta: metav1.ObjectMeta{Name: "machine-1-0-1", Namespace: "default"}},
			newIPAddress("addr-a", "10.0.0.5", "10.0.0.1", 24),
		)
		r := &ScvmmMachineReconciler{Client: c}
		machine := newIPAMMachine("pool-a", "pool-b")

		g.Expect(r.reconcileIPAddressClaims(ctx, machine)).To(Equal(false))

		cond := conditions.Get(machine, IPAddressClaimed)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(WaitingForIPAddressReason))
	})

	t.Run("fails when pools of one device disagree on the gateway", func(t *testing.T) {
		g := NewWithT(t)
		c := newFakeClient(
			newFulfilledClaim("machine-1-0-0", "addr-a"),
			newFulfilledClaim("machine-1-0-1", "addr-b"),
			newIPAddress("addr-a", "10.0.0.5", "10.0.0.1", 24),
			newIPAddress("addr-b", "10.1.0.5", "10.1.0.1", 24),
		)
		r := &ScvmmMachineReconciler{Client: c}
		machine := newIPAMMachine("pool-a", "pool-b")

		_, err := r.reconcileIPAddressClaims(ctx, machine)
		g.Expect(err).To(MatchError(ContainSubstring("Different gateways")))
		g.Expect(conditions.Get(machine, IPAddressClaimed).Status).To(Equal(metav1.ConditionFalse))
	})

	t.Run("fails when the referenced IPAddress is missing", func(t *testing.T) {
		g := NewWithT(t)
		c := newFakeClient(newFulfilledClaim("machine-1-0-0", "gone"))
		r := &ScvmmMachineReconciler{Client: c}

		_, err := r.reconcileIPAddressClaims(ctx, newIPAMMachine("pool-a"))
		g.Expect(err).NotTo(Succeed())
	})
}

func TestDeleteIPAddressClaimsRemovesFinalizers(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	claim := newFulfilledClaim("machine-1-0-0", "")
	claim.Finalizers = []string{IPAddressClaimFinalizer}
	c := newFakeClient(claim)
	r := &ScvmmMachineReconciler{Client: c}

	g.Expect(r.deleteIPAddressClaims(ctx, newIPAMMachine("pool-a", "pool-b"))).To(Succeed(), "missing claims are skipped")

	got := &ipamv1.IPAddressClaim{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(claim), got)).To(Succeed())
	g.Expect(got.Finalizers).To(BeEmpty())
}

func TestHasAllIPAddresses(t *testing.T) {
	pool := []corev1.TypedLocalObjectReference{testPoolRef("a")}
	tests := []struct {
		name string
		dev  infrav1.NetworkDevice
		want bool
	}{
		{"complete", infrav1.NetworkDevice{Gateway: "10.0.0.1", IPAddresses: []string{"10.0.0.5/24"}, AddressesFromPools: pool}, true},
		{"no gateway", infrav1.NetworkDevice{IPAddresses: []string{"10.0.0.5/24"}}, false},
		{"no addresses", infrav1.NetworkDevice{Gateway: "10.0.0.1"}, false},
		{"fewer addresses than pools", infrav1.NetworkDevice{Gateway: "10.0.0.1", IPAddresses: []string{"10.0.0.5/24"}, AddressesFromPools: append(pool, pool...)}, false},
		{"empty address", infrav1.NetworkDevice{Gateway: "10.0.0.1", IPAddresses: []string{""}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			NewWithT(t).Expect(hasAllIPAddresses(&infrav1.Networking{Devices: []infrav1.NetworkDevice{tt.dev}})).To(Equal(tt.want))
		})
	}
	NewWithT(t).Expect(hasAllIPAddresses(&infrav1.Networking{})).To(BeTrue(), "no devices, nothing missing")
}
