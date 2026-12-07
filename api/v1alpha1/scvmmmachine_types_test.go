package v1alpha1

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

func quantity(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}

func TestVmDiskEquals(t *testing.T) {
	// Separately parsed quantities are different pointers with the same value
	a := []VmDisk{{Size: quantity("40Gi"), Dynamic: true}}
	b := []VmDisk{{Size: quantity("40Gi"), Dynamic: true}}

	tests := []struct {
		name        string
		left, right []VmDisk
		want        bool
	}{
		{"both nil", nil, nil, true},
		{"nil and non-nil", nil, a, false},
		{"equal values", a, b, true},
		{"different size", a, []VmDisk{{Size: quantity("50Gi"), Dynamic: true}}, false},
		{"different length", a, append(b, VmDisk{}), false},
		{"different flag", a, []VmDisk{{Size: quantity("40Gi")}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := VmDiskEquals(tt.left, tt.right); got != tt.want {
				t.Errorf("VmDiskEquals() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCopyNonZeroTo(t *testing.T) {
	t.Run("nothing to copy", func(t *testing.T) {
		out := ScvmmMachineSpec{VMName: "vm01", CPUCount: 2}
		if (&ScvmmMachineSpec{}).CopyNonZeroTo(&out) {
			t.Error("empty spec must not report a change")
		}
		if out.VMName != "vm01" || out.CPUCount != 2 {
			t.Errorf("destination was modified: %+v", out)
		}
	})

	t.Run("copies only non-zero fields", func(t *testing.T) {
		in := ScvmmMachineSpec{VMTemplate: "template", CPUCount: 4, HardwareProfile: "Large"}
		out := ScvmmMachineSpec{VMName: "vm01", CPUCount: 2}
		if !in.CopyNonZeroTo(&out) {
			t.Error("expected a change")
		}
		if out.VMName != "vm01" || out.VMTemplate != "template" || out.CPUCount != 4 || out.HardwareProfile != "Large" {
			t.Errorf("unexpected result: %+v", out)
		}
	})

	t.Run("disks are copied when they differ", func(t *testing.T) {
		in := ScvmmMachineSpec{Disks: []VmDisk{{Size: quantity("80Gi")}}}
		out := ScvmmMachineSpec{Disks: []VmDisk{{Size: quantity("40Gi")}}}
		if !in.CopyNonZeroTo(&out) {
			t.Error("expected a change")
		}
		if out.Disks[0].Size.Cmp(*quantity("80Gi")) != 0 {
			t.Errorf("disks were not copied: %+v", out.Disks)
		}
	})

	t.Run("equal disks and memory are not a change", func(t *testing.T) {
		in := ScvmmMachineSpec{Disks: []VmDisk{{Size: quantity("40Gi")}}, Memory: quantity("8Gi")}
		out := ScvmmMachineSpec{Disks: []VmDisk{{Size: quantity("40Gi")}}, Memory: quantity("8Gi")}
		if in.CopyNonZeroTo(&out) {
			t.Error("equal values must not report a change")
		}
	})

	t.Run("memory is copied when it differs", func(t *testing.T) {
		in := ScvmmMachineSpec{Memory: quantity("16Gi")}
		out := ScvmmMachineSpec{Memory: quantity("8Gi")}
		if !in.CopyNonZeroTo(&out) || out.Memory.Cmp(*quantity("16Gi")) != 0 {
			t.Errorf("memory was not copied: %v", out.Memory)
		}
	})
}
