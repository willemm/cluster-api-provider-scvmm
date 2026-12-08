package controllers

import (
	"context"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/willemm/cluster-api-provider-scvmm/api/v1alpha1"
)

func TestBaseName(t *testing.T) {
	g := NewWithT(t)
	g.Expect(baseName(`\\scvmm\MSSCVMMLibrary\cloud-init\vm01_cloud-init.iso`)).To(Equal("vm01_cloud-init.iso"))
	g.Expect(baseName("/var/lib/file.vhdx")).To(Equal("file.vhdx"))
	g.Expect(baseName("file.iso")).To(Equal("file.iso"))
	g.Expect(baseName("")).To(Equal(""))
}

func TestWinPathSplit(t *testing.T) {
	g := NewWithT(t)

	dir, file := winPathSplit(`C:\ClusterStorage\Volume1\disk.vhdx`)
	g.Expect(dir).To(Equal(`C:\ClusterStorage\Volume1`))
	g.Expect(file).To(Equal("disk.vhdx"))

	dir, file = winPathSplit("disk.vhdx")
	g.Expect(dir).To(BeEmpty())
	g.Expect(file).To(Equal("disk.vhdx"))
}

func TestIncrementString(t *testing.T) {
	tests := map[string]string{
		"vm01": "vm02",
		"vm09": "vm10",
		"vm19": "vm20",
		"vm99": "vn00",
		"99":   "00",
		"vma":  "vmb",
		"vmz":  "vna",
		"az":   "ba",
		"zz":   "aa",
		"VMA":  "VMB",
		"AZ":   "BA",
		"a9":   "b0",
		"7":    "8",
		"":     "",
	}
	for in, want := range tests {
		if got := incrementString(in); got != want {
			t.Errorf("incrementString(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEqualStringMap(t *testing.T) {
	g := NewWithT(t)
	// The source (desired) map only has to be contained in the target (actual) map
	g.Expect(equalStringMap(nil, nil)).To(BeTrue())
	g.Expect(equalStringMap(nil, map[string]string{"a": "1"})).To(BeTrue())
	g.Expect(equalStringMap(map[string]string{"a": "1"}, map[string]string{"a": "1", "b": "2"})).To(BeTrue())
	g.Expect(equalStringMap(map[string]string{"a": "1"}, map[string]string{"a": "2"})).To(BeFalse())
	g.Expect(equalStringMap(map[string]string{"a": "1"}, map[string]string{"b": "1"})).To(BeFalse())
	g.Expect(equalStringMap(map[string]string{"a": "1"}, nil)).To(BeFalse())
}

func TestMakeDisksJSON(t *testing.T) {
	g := NewWithT(t)
	size := resource.MustParse("40Gi")
	iops := resource.MustParse("500")

	out, err := makeDisksJSON([]infrav1.VmDisk{
		{Size: &size, Dynamic: true, VolumeType: "BootAndSystem", StorageQoSPolicy: "gold", IOPSMaximum: &iops},
		{VHDisk: "base.vhdx"},
		{
			Size: &size,
			PersistentDisk: &infrav1.VmPersistentDisk{
				Disk: &infrav1.ScvmmPersistentDiskReference{VMHost: "hv01", Path: `C:\Disks`, Filename: "data.vhdx"},
			},
		},
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(string(out)).To(MatchJSON(`[
		{"sizeMB": 40960, "dynamic": true, "volumeType": "BootAndSystem", "storageQoSPolicy": "gold", "iopsMaximum": 500, "vmHost": ""},
		{"sizeMB": 0, "vhDisk": "base.vhdx", "dynamic": false, "iopsMaximum": 0, "vmHost": ""},
		{"sizeMB": 40960, "dynamic": false, "iopsMaximum": 0, "path": "C:\\Disks", "filename": "data.vhdx", "vmHost": "hv01"}
	]`))

	empty, err := makeDisksJSON(nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(string(empty)).To(Equal("[]"))
}

func TestVMDiskByLun(t *testing.T) {
	g := NewWithT(t)
	vm := VMResult{VirtualDisks: []VMResultDisk{{LUN: 0, Filename: "os.vhdx"}, {LUN: 2, Filename: "data.vhdx"}}}

	g.Expect(vmDiskByLun(vm, 2)).NotTo(BeNil())
	g.Expect(vmDiskByLun(vm, 2).Filename).To(Equal("data.vhdx"))
	g.Expect(vmDiskByLun(vm, 1)).To(BeNil())
}

func TestVMHasPersistentDisks(t *testing.T) {
	g := NewWithT(t)
	machine := &infrav1.ScvmmMachine{}
	g.Expect(vmHasPersistentDisks(machine)).To(BeFalse())

	machine.Spec.Disks = []infrav1.VmDisk{{}, {PersistentDisk: &infrav1.VmPersistentDisk{}}}
	g.Expect(vmHasPersistentDisks(machine)).To(BeFalse(), "a claim without an assigned disk doesn't count")

	machine.Spec.Disks[1].PersistentDisk.Disk = &infrav1.ScvmmPersistentDiskReference{Name: "pd"}
	g.Expect(vmHasPersistentDisks(machine)).To(BeTrue())
}

func TestVMNeedsExpandDisks(t *testing.T) {
	gi := func(s string) *resource.Quantity { q := resource.MustParse(s); return &q }

	tests := []struct {
		name  string
		disks []infrav1.VmDisk
		vm    VMResult
		want  bool
	}{
		{
			name:  "disk already big enough",
			disks: []infrav1.VmDisk{{Size: gi("40Gi")}},
			vm:    VMResult{VirtualDisks: []VMResultDisk{{LUN: 0, MaximumSize: 40 << 30}}},
			want:  false,
		},
		{
			name:  "tolerates rounding down by less than 1MiB",
			disks: []infrav1.VmDisk{{Size: gi("40Gi")}},
			vm:    VMResult{VirtualDisks: []VMResultDisk{{LUN: 0, MaximumSize: 40<<30 - 512*1024}}},
			want:  false,
		},
		{
			name:  "disk too small",
			disks: []infrav1.VmDisk{{Size: gi("40Gi")}},
			vm:    VMResult{VirtualDisks: []VMResultDisk{{LUN: 0, MaximumSize: 20 << 30}}},
			want:  true,
		},
		{
			name:  "iops limit differs",
			disks: []infrav1.VmDisk{{Size: gi("10Gi"), IOPSMaximum: gi("500")}},
			vm:    VMResult{VirtualDisks: []VMResultDisk{{LUN: 0, MaximumSize: 10 << 30, IOPSMaximum: 100}}},
			want:  true,
		},
		{
			name:  "missing disk must be added",
			disks: []infrav1.VmDisk{{Size: gi("10Gi")}},
			vm:    VMResult{},
			want:  true,
		},
		{
			name:  "persistent disk without assigned disk is not added yet",
			disks: []infrav1.VmDisk{{PersistentDisk: &infrav1.VmPersistentDisk{}}},
			vm:    VMResult{},
			want:  false,
		},
		{
			name:  "persistent disk with assigned disk must be attached",
			disks: []infrav1.VmDisk{{PersistentDisk: &infrav1.VmPersistentDisk{Disk: &infrav1.ScvmmPersistentDiskReference{Name: "pd"}}}},
			vm:    VMResult{},
			want:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			machine := &infrav1.ScvmmMachine{Spec: infrav1.ScvmmMachineSpec{Disks: tt.disks}}
			NewWithT(t).Expect(vmNeedsExpandDisks(machine, tt.vm)).To(Equal(tt.want))
		})
	}
}

func TestVMNeedsStaticAddresses(t *testing.T) {
	g := NewWithT(t)
	machine := &infrav1.ScvmmMachine{Spec: infrav1.ScvmmMachineSpec{Networking: &infrav1.Networking{
		Devices: []infrav1.NetworkDevice{{StaticIPAddressPools: []string{"pool"}}},
	}}}

	g.Expect(vmNeedsStaticAddresses(machine, VMResult{NetworkAdapters: []VMResultNetwork{{}}})).To(BeTrue())
	g.Expect(vmNeedsStaticAddresses(machine, VMResult{NetworkAdapters: []VMResultNetwork{{IPv4Addresses: []string{"10.0.0.2"}}}})).To(BeFalse())
	g.Expect(vmNeedsStaticAddresses(machine, VMResult{})).To(BeFalse(), "no adapters yet")

	machine.Spec.Networking.Devices[0].StaticIPAddressPools = nil
	g.Expect(vmNeedsStaticAddresses(machine, VMResult{NetworkAdapters: []VMResultNetwork{{}}})).To(BeFalse())
}

func TestVMNeedsCloudInit(t *testing.T) {
	secretName := "bootstrap-secret"
	withSecret := &clusterv1.Bootstrap{DataSecretName: &secretName}
	ciPath := `\\scvmm\lib\cloud-init\vm01_cloud-init.iso`
	networking := func(devs ...infrav1.NetworkDevice) *infrav1.Networking {
		return &infrav1.Networking{Devices: devs}
	}

	tests := []struct {
		name    string
		machine infrav1.ScvmmMachineSpec
		ciPath  string
		vm      VMResult
		want    bool
	}{
		{
			name:    "bootstrap without secret never gets cloud-init",
			machine: infrav1.ScvmmMachineSpec{Bootstrap: &clusterv1.Bootstrap{}, Networking: networking()},
			ciPath:  ciPath,
			want:    false,
		},
		{
			name:    "no path yet and no network config pending",
			machine: infrav1.ScvmmMachineSpec{Bootstrap: withSecret, Networking: networking()},
			want:    true,
		},
		{
			name:    "no path yet but addresses are not known",
			machine: infrav1.ScvmmMachineSpec{Networking: networking(infrav1.NetworkDevice{})},
			want:    false,
		},
		{
			name:    "no path yet, hyperv integration needs no addresses",
			machine: infrav1.ScvmmMachineSpec{Networking: networking(infrav1.NetworkDevice{HypervIntegration: true})},
			want:    true,
		},
		{
			name:    "iso already attached",
			machine: infrav1.ScvmmMachineSpec{Networking: networking()},
			ciPath:  ciPath,
			vm: VMResult{ISOs: []struct {
				Size     int64
				Filename string
			}{{Filename: "vm01_cloud-init.iso"}}},
			want: false,
		},
		{
			name:    "vhd already attached",
			machine: infrav1.ScvmmMachineSpec{Networking: networking()},
			ciPath:  `\\scvmm\lib\cloud-init\vm01_cloud-init.vhdx`,
			vm:      VMResult{VirtualDisks: []VMResultDisk{{Filename: "vm01_cloud-init.vhdx"}}},
			want:    false,
		},
		{
			name:    "path known but not attached",
			machine: infrav1.ScvmmMachineSpec{Networking: networking()},
			ciPath:  ciPath,
			want:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			machine := &infrav1.ScvmmMachine{Spec: tt.machine}
			NewWithT(t).Expect(vmNeedsCloudInit(tt.ciPath, machine, tt.vm)).To(Equal(tt.want))
		})
	}
}

func TestScvmmMachineOwnerReference(t *testing.T) {
	g := NewWithT(t)
	machine := &infrav1.ScvmmMachine{ObjectMeta: metav1.ObjectMeta{Name: "m1", UID: types.UID("uid-1")}}

	ref := scvmmMachineOwnerReference(machine, true)
	g.Expect(ref.APIVersion).To(Equal(infrav1.GroupVersion.String()))
	g.Expect(ref.Kind).To(Equal("ScvmmMachine"))
	g.Expect(ref.Name).To(Equal("m1"))
	g.Expect(ref.UID).To(Equal(types.UID("uid-1")))
	g.Expect(*ref.Controller).To(BeTrue())
	g.Expect(*scvmmMachineOwnerReference(machine, false).Controller).To(BeFalse())
}

func TestGetBootstrapData(t *testing.T) {
	g := NewWithT(t)
	newSecret := func(name string, data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Data: data}
	}
	r := &ScvmmMachineReconciler{Client: newFakeClient(
		newSecret("good", map[string][]byte{"value": []byte("#cloud-config")}),
		newSecret("nokey", map[string][]byte{"other": []byte("x")}),
	)}

	data, err := r.getBootstrapData(context.Background(), "good", "default")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(string(data)).To(Equal("#cloud-config"))

	_, err = r.getBootstrapData(context.Background(), "nokey", "default")
	g.Expect(err).To(MatchError(ContainSubstring("secret value key is missing")))

	_, err = r.getBootstrapData(context.Background(), "missing", "default")
	g.Expect(err).To(HaveOccurred())
}

func newNamePool(ranges ...infrav1.VmNameRange) *infrav1.ScvmmNamePool {
	return &infrav1.ScvmmNamePool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"},
		Spec:       infrav1.ScvmmNamePoolSpec{VMNameRanges: ranges},
	}
}

func newPoolMachine(name, vmName string) *infrav1.ScvmmMachine {
	return &infrav1.ScvmmMachine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: infrav1.ScvmmMachineSpec{
			VMName:         vmName,
			VMNameFromPool: &infrav1.VmNamePoolReference{Name: "pool"},
		},
	}
}

// scvmmNamesInUse fakes SCVMM: the given VM names already exist there.
func scvmmNamesInUse(names ...string) func(WinrmCommand) WinrmResult {
	return func(cmd WinrmCommand) WinrmResult {
		for _, n := range names {
			if strings.Contains(string(cmd.input), "'"+n+"'") {
				return WinrmResult{stdout: []byte(`{"VMIDs": ["existing-id"]}`)}
			}
		}
		return WinrmResult{stdout: []byte(`{"VMIDs": []}`)}
	}
}

func getNamePool(g *WithT, c client.Client) *infrav1.ScvmmNamePool {
	pool := &infrav1.ScvmmNamePool{}
	g.Expect(c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "pool"}, pool)).To(Succeed())
	return pool
}

func TestGenerateVMName(t *testing.T) {
	ctx := context.Background()

	t.Run("allocates first free name and records ownership and counts", func(t *testing.T) {
		g := NewWithT(t)
		fakeWinrmWorker(t, scvmmNamesInUse())
		machine := newPoolMachine("m1", "")
		c := newFakeClient(newNamePool(infrav1.VmNameRange{Start: "vm01", End: "vm03"}), machine)
		r := &ScvmmMachineReconciler{Client: c}

		name, err := r.generateVMName(ctx, machine)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(name).To(Equal("vm01"))

		pool := getNamePool(g, c)
		g.Expect(pool.Status.VMNameOwners).To(Equal(map[string]string{"vm01": "m1"}))
		g.Expect(*pool.Status.Counts).To(Equal(infrav1.ScvmmPoolCounts{Total: 3, Used: 1, Free: 2}))
	})

	t.Run("is idempotent for a machine that already owns a name", func(t *testing.T) {
		g := NewWithT(t)
		sent := fakeWinrmWorker(t, scvmmNamesInUse())
		machine := newPoolMachine("m1", "")
		pool := newNamePool(infrav1.VmNameRange{Start: "vm01", End: "vm03"})
		pool.Status.VMNameOwners = map[string]string{"vm02": "m1"}
		r := &ScvmmMachineReconciler{Client: newFakeClient(pool, machine)}

		name, err := r.generateVMName(ctx, machine)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(name).To(Equal("vm02"))
		g.Expect(sent).To(BeEmpty(), "no need to ask SCVMM")
	})

	t.Run("skips names owned by other machines and names that exist in SCVMM", func(t *testing.T) {
		g := NewWithT(t)
		fakeWinrmWorker(t, scvmmNamesInUse("vm02"))
		other := newPoolMachine("other", "vm01")
		machine := newPoolMachine("m1", "")
		c := newFakeClient(newNamePool(infrav1.VmNameRange{Start: "vm01", End: "vm04"}), other, machine)
		r := &ScvmmMachineReconciler{Client: c}

		name, err := r.generateVMName(ctx, machine)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(name).To(Equal("vm03"))

		pool := getNamePool(g, c)
		g.Expect(pool.Status.VMNameOwners).To(Equal(map[string]string{"vm01": "other", "vm03": "m1"}))
		g.Expect(*pool.Status.Counts).To(Equal(infrav1.ScvmmPoolCounts{Total: 4, Used: 2, Free: 2}))
	})

	t.Run("adds the postfix to generated names", func(t *testing.T) {
		g := NewWithT(t)
		fakeWinrmWorker(t, scvmmNamesInUse())
		machine := newPoolMachine("m1", "")
		r := &ScvmmMachineReconciler{Client: newFakeClient(newNamePool(infrav1.VmNameRange{Start: "node1", End: "node2", Postfix: "-k8s"}), machine)}

		name, err := r.generateVMName(ctx, machine)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(name).To(Equal("node1-k8s"))
	})

	t.Run("single name range", func(t *testing.T) {
		g := NewWithT(t)
		fakeWinrmWorker(t, scvmmNamesInUse())
		machine := newPoolMachine("m1", "")
		r := &ScvmmMachineReconciler{Client: newFakeClient(newNamePool(infrav1.VmNameRange{Start: "solo"}), machine)}

		name, err := r.generateVMName(ctx, machine)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(name).To(Equal("solo"))
	})

	t.Run("fails when the pool is exhausted", func(t *testing.T) {
		g := NewWithT(t)
		fakeWinrmWorker(t, scvmmNamesInUse())
		other := newPoolMachine("other", "vm01")
		machine := newPoolMachine("m1", "")
		r := &ScvmmMachineReconciler{Client: newFakeClient(newNamePool(infrav1.VmNameRange{Start: "vm01", End: "vm01"}), other, machine)}

		_, err := r.generateVMName(ctx, machine)
		g.Expect(err).To(MatchError(ContainSubstring("All vmnames in range")))
	})

	t.Run("fails when the pool does not exist", func(t *testing.T) {
		g := NewWithT(t)
		machine := newPoolMachine("m1", "")
		r := &ScvmmMachineReconciler{Client: newFakeClient(machine)}

		_, err := r.generateVMName(ctx, machine)
		g.Expect(err).To(HaveOccurred())
	})

	t.Run("propagates SCVMM errors", func(t *testing.T) {
		g := NewWithT(t)
		fakeWinrmWorker(t, respondWith(`{"Error": "scvmm down"}`))
		machine := newPoolMachine("m1", "")
		r := &ScvmmMachineReconciler{Client: newFakeClient(newNamePool(infrav1.VmNameRange{Start: "vm01", End: "vm02"}), machine)}

		_, err := r.generateVMName(ctx, machine)
		g.Expect(err).To(MatchError(ContainSubstring("scvmm down")))
	})
}

func TestRemoveVMNameInPool(t *testing.T) {
	ctx := context.Background()

	t.Run("releases the name of the removed machine and drops stale owners", func(t *testing.T) {
		g := NewWithT(t)
		pool := newNamePool(infrav1.VmNameRange{Start: "vm01", End: "vm05"})
		pool.Status.VMNameOwners = map[string]string{"vm01": "m1", "vm02": "m2", "vm03": "deleted-machine"}
		pool.Status.Counts = &infrav1.ScvmmPoolCounts{Total: 5, Used: 3, Free: 2}
		m1, m2 := newPoolMachine("m1", "vm01"), newPoolMachine("m2", "vm02")
		c := newFakeClient(pool, m1, m2)
		r := &ScvmmMachineReconciler{Client: c}

		g.Expect(r.removeVMNameInPool(ctx, m1)).To(Succeed())

		got := getNamePool(g, c)
		g.Expect(got.Status.VMNameOwners).To(Equal(map[string]string{"vm02": "m2"}))
		g.Expect(got.Status.Counts.Used).To(Equal(2))
		g.Expect(got.Status.Counts.Free).To(Equal(3))
	})

	t.Run("ignores a missing pool", func(t *testing.T) {
		g := NewWithT(t)
		m1 := newPoolMachine("m1", "vm01")
		r := &ScvmmMachineReconciler{Client: newFakeClient(m1)}
		g.Expect(r.removeVMNameInPool(ctx, m1)).To(Succeed())
	})
}

func TestOwnerMarkerAndDescription(t *testing.T) {
	g := NewWithT(t)
	machine := &infrav1.ScvmmMachine{ObjectMeta: metav1.ObjectMeta{Name: "worker-1", Namespace: "cluster-x", UID: "abc-123"}}
	tag := "[capi-scvmm: cluster-x/worker-1 uid:abc-123]"

	g.Expect(ownerMarker(machine)).To(Equal("uid:abc-123]"))
	g.Expect(ownerTag(machine)).To(Equal(tag))
	g.Expect(vmDescription(machine)).To(Equal(tag))

	machine.Spec.VMOptions = &infrav1.VmOptions{Description: "my vm"}
	g.Expect(vmDescription(machine)).To(Equal("my vm\r\n"+tag), "a user description is kept, the tag goes on its own line")

	machine.Spec.VMOptions.Description = "my vm\r\n" + tag
	g.Expect(vmDescription(machine)).To(Equal("my vm\r\n"+tag), "the tag is not added twice")

	machine.UID = ""
	g.Expect(ownerMarker(machine)).To(BeEmpty())
	g.Expect(ownerTag(machine)).To(BeEmpty())
	g.Expect(vmDescription(machine)).To(Equal("my vm\r\n"+tag), "without a uid there is nothing to add or look up")
}

// reconcileCreate runs reconcileNormal for a machine without a VM in SCVMM, with a fake
// SCVMM that answers FindVMByOwner with findResponse and CreateVM with a new VM.
// It returns the machine as stored afterwards, the reconcile error and the commands sent to SCVMM.
func reconcileCreate(t *testing.T, machine *infrav1.ScvmmMachine, findResponse string) (*infrav1.ScvmmMachine, error, []string) {
	t.Helper()
	g := NewWithT(t)
	c := newFakeClient(machine)
	sent := fakeWinrmWorker(t, func(cmd WinrmCommand) WinrmResult {
		switch {
		case strings.HasPrefix(string(cmd.input), "FindVMByOwner"):
			return WinrmResult{stdout: []byte(findResponse)}
		case strings.HasPrefix(string(cmd.input), "CreateVM"):
			return WinrmResult{stdout: []byte(`{"Id": "new-id", "Name": "vm01", "Status": "UnderCreation"}`)}
		case strings.HasPrefix(string(cmd.input), "GetVM "):
			return WinrmResult{stdout: []byte(`{"Message": "VM with id stale-id not found"}`)}
		}
		return WinrmResult{stdout: []byte(`{"VMIDs": []}`)}
	})

	stored := &infrav1.ScvmmMachine{}
	g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(machine), stored)).To(Succeed())
	patchHelper, err := patch.NewHelper(stored, c)
	g.Expect(err).NotTo(HaveOccurred())
	ctx := context.WithValue(context.Background(), "patchHelper", patchHelper)

	r := &ScvmmMachineReconciler{Client: c, recorder: record.NewFakeRecorder(100)}
	_, reconcileErr := r.reconcileNormal(ctx, nil, nil, stored)

	result := &infrav1.ScvmmMachine{}
	g.Expect(c.Get(context.Background(), client.ObjectKeyFromObject(machine), result)).To(Succeed())
	var commands []string
	for len(sent) > 0 {
		commands = append(commands, <-sent)
	}
	return result, reconcileErr, commands
}

func newCreatableMachine(id string) *infrav1.ScvmmMachine {
	return &infrav1.ScvmmMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "vm01", Namespace: "default", UID: "uid-1"},
		Spec: infrav1.ScvmmMachineSpec{
			VMName:     "vm01",
			Id:         id,
			Cloud:      "cloud",
			HostGroup:  "hostgroup",
			Bootstrap:  &clusterv1.Bootstrap{},
			Networking: &infrav1.Networking{},
		},
	}
}

func commandsWithPrefix(commands []string, prefix string) []string {
	var found []string
	for _, c := range commands {
		if strings.HasPrefix(c, prefix) {
			found = append(found, c)
		}
	}
	return found
}

func TestReconcileAdoptsVMThatWasAlreadyCreated(t *testing.T) {
	g := NewWithT(t)
	// A previous CreateVM made this VM, but the controller never saved its id
	machine, err, commands := reconcileCreate(t, newCreatableMachine(""),
		`{"Id": "orphan-id", "Name": "vm01", "Status": "PowerOff"}`)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(commandsWithPrefix(commands, "CreateVM")).To(BeEmpty(), "must not create a duplicate VM")
	g.Expect(machine.Spec.Id).To(Equal("orphan-id"))
	g.Expect(machine.Spec.ProviderID).To(Equal("scvmm://uid-1"))
	g.Expect(machine.Status.VMStatus).To(Equal("PowerOff"))
	find := commandsWithPrefix(commands, "FindVMByOwner")
	g.Expect(find).To(HaveLen(1))
	g.Expect(find[0]).To(ContainSubstring("-VMName 'vm01' -Marker 'uid:uid-1]'"))
}

func TestReconcileAdoptsVMWhenGetVMDoesNotFindStaleId(t *testing.T) {
	g := NewWithT(t)
	// GetVM can come back empty although the VM exists (SCVMM hiccup); that must not lead to a second VM
	machine, err, commands := reconcileCreate(t, newCreatableMachine("stale-id"),
		`{"Id": "real-id", "Name": "vm01", "Status": "PowerOff"}`)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(commandsWithPrefix(commands, "GetVM ")).To(HaveLen(1))
	g.Expect(commandsWithPrefix(commands, "CreateVM")).To(BeEmpty())
	g.Expect(machine.Spec.Id).To(Equal("real-id"))
}

func TestReconcileCreatesVMWithOwnerMarker(t *testing.T) {
	g := NewWithT(t)
	m := newCreatableMachine("")
	m.Spec.VMOptions = &infrav1.VmOptions{Description: "my vm", StartAction: "NeverAutoTurnOnVM"}
	machine, err, commands := reconcileCreate(t, m, `{"Message": "No VM named vm01 owned by marker"}`)

	g.Expect(err).NotTo(HaveOccurred())
	create := commandsWithPrefix(commands, "CreateVM")
	g.Expect(create).To(HaveLen(1))
	g.Expect(create[0]).To(ContainSubstring(`"description":"my vm\r\n[capi-scvmm: default/vm01 uid:uid-1]"`))
	g.Expect(strings.Count(create[0], "\n")).To(Equal(1), "the command must stay on one line, the newline is JSON escaped")
	g.Expect(create[0]).To(ContainSubstring(`"startAction":"NeverAutoTurnOnVM"`), "other options are passed on")
	g.Expect(machine.Spec.Id).To(Equal("new-id"))
	g.Expect(machine.Spec.VMOptions.Description).To(Equal("my vm"), "the marker is not written back to the spec")
}

func TestReconcileDoesNotCreateVMWhenLookupFails(t *testing.T) {
	g := NewWithT(t)
	// Two VMs with the marker, or SCVMM errors: unknown state, so creating another VM would be wrong
	machine, _, commands := reconcileCreate(t, newCreatableMachine(""), `{"Error": "Found 2 VMs named vm01"}`)

	g.Expect(commandsWithPrefix(commands, "CreateVM")).To(BeEmpty())
	g.Expect(machine.Spec.Id).To(BeEmpty())
}

func TestHasAllClaimedIPAddresses(t *testing.T) {
	g := NewWithT(t)
	poolRef := []corev1.TypedLocalObjectReference{{Name: "pool"}}
	networking := func(devs ...infrav1.NetworkDevice) *infrav1.Networking {
		return &infrav1.Networking{Devices: devs}
	}

	g.Expect(hasAllClaimedIPAddresses(networking())).To(BeTrue())
	g.Expect(hasAllClaimedIPAddresses(networking(infrav1.NetworkDevice{StaticIPAddressPools: []string{"scvmm-pool"}}))).To(BeTrue(),
		"static ip pool addresses are assigned by SCVMM after the VM is created")
	g.Expect(hasAllClaimedIPAddresses(networking(infrav1.NetworkDevice{AddressesFromPools: poolRef}))).To(BeFalse())
	g.Expect(hasAllClaimedIPAddresses(networking(
		infrav1.NetworkDevice{StaticIPAddressPools: []string{"scvmm-pool"}},
		infrav1.NetworkDevice{AddressesFromPools: poolRef, Gateway: "10.0.0.1"},
	))).To(BeFalse(), "a claim without address")
	g.Expect(hasAllClaimedIPAddresses(networking(
		infrav1.NetworkDevice{StaticIPAddressPools: []string{"scvmm-pool"}},
		infrav1.NetworkDevice{AddressesFromPools: poolRef, Gateway: "10.0.0.1", IPAddresses: []string{"10.0.0.5/24"}},
	))).To(BeTrue())
}

func TestReconcileCreatesVMWithStaticIPAddressPool(t *testing.T) {
	g := NewWithT(t)
	m := newCreatableMachine("")
	m.Spec.Networking.Devices = []infrav1.NetworkDevice{{DeviceName: "eth0", VMNetwork: "net", StaticIPAddressPools: []string{"scvmm-pool"}}}
	machine, err, commands := reconcileCreate(t, m, `{"Message": "No VM named vm01 owned by marker"}`)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(commandsWithPrefix(commands, "CreateVM")).To(HaveLen(1), "the VM must not wait for an address that SCVMM only assigns after creation")
	g.Expect(machine.Spec.Id).To(Equal("new-id"))
}
