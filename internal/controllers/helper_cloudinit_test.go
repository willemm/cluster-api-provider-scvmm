package controllers

import (
	"bytes"
	"testing"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1 "github.com/willemm/cluster-api-provider-scvmm/api/v1alpha1"
)

// Every combination of device type and filesystem that a ScvmmProvider can
// select has to produce a readable image through the registered handlers.
func TestRegisteredCloudInitHandlers(t *testing.T) {
	files := testCloudInitFiles()

	for deviceType := range cloudInitDeviceTypeExtensions {
		for _, fsType := range []string{"", "iso9660", "vfat"} {
			t.Run("device="+deviceType+"/fs="+fsType, func(t *testing.T) {
				g := NewWithT(t)

				devHandler, ok := DeviceHandlers[deviceType]
				g.Expect(ok).To(BeTrue(), "no device handler for %q", deviceType)
				fsHandler, ok := FilesystemHandlers[fsType]
				g.Expect(ok).To(BeTrue(), "no filesystem handler for %q", fsType)

				fh := &memWriterAt{}
				g.Expect(devHandler(fh, fsHandler, files)).To(Succeed())
				g.Expect(fh.buf).NotTo(BeEmpty())

				// Default filesystem is iso9660
				if fsType == "" || fsType == "iso9660" {
					g.Expect(bytes.Contains(fh.buf, []byte("CD001"))).To(BeTrue())
				} else {
					g.Expect(bytes.Contains(fh.buf, []byte("MSWIN4.1"))).To(BeTrue())
				}
			})
		}
	}
}

func TestCloudInitDeviceTypeExtensions(t *testing.T) {
	g := NewWithT(t)
	g.Expect(cloudInitDeviceTypeExtensions).To(Equal(map[string]string{
		"":       "iso",
		"dvd":    "iso",
		"floppy": "vfd",
		"scsi":   "vhdx",
		"ide":    "vhdx",
	}))
}

func TestRenderHostname(t *testing.T) {
	newMachine := func(vmName, hostname, domain string) *infrav1.ScvmmMachine {
		return &infrav1.ScvmmMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "machine-1", Namespace: "default"},
			Spec: infrav1.ScvmmMachineSpec{
				VMName:     vmName,
				Hostname:   hostname,
				Networking: &infrav1.Networking{Domain: domain},
			},
		}
	}

	tests := []struct {
		name    string
		machine *infrav1.ScvmmMachine
		want    string
		wantErr bool
	}{
		{
			name:    "template using spec fields",
			machine: newMachine("vm01", "{{ .spec.vmName }}.{{ .spec.networking.domain }}", "example.com"),
			want:    "vm01.example.com",
		},
		{
			name:    "sprig functions and metadata are available",
			machine: newMachine("VM01", "{{ .spec.vmName | lower }}-{{ .metadata.name }}", "example.com"),
			want:    "vm01-machine-1",
		},
		{
			// This is the default that the CRD applies to spec.hostname
			name:    "CRD default template strips the domain part of the vm name",
			machine: newMachine("vm01.old.example.com", `{{ regexReplaceAll "\\..*$" .spec.vmName "" }}.{{ .spec.networking.domain }}`, "example.com"),
			want:    "vm01.example.com",
		},
		{
			name:    "built-in fallback when spec.hostname is empty",
			machine: newMachine("vm01.old.example.com", "", "example.com"),
			want:    "vm01.example.com",
		},
		{
			name:    "invalid template",
			machine: newMachine("vm01", "{{ .spec.vmName", "example.com"),
			wantErr: true,
		},
		{
			name:    "unknown function",
			machine: newMachine("vm01", "{{ nosuchfunction }}", "example.com"),
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			got, err := renderHostname(tt.machine)
			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tt.want))
		})
	}
}
