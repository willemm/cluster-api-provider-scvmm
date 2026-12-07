package controllers

import (
	"bytes"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ipamv1 "sigs.k8s.io/cluster-api/api/ipam/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav1 "github.com/willemm/cluster-api-provider-scvmm/api/v1alpha1"
)

// newTestScheme returns a scheme with all the types the controllers use.
func newTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme,
		infrav1.AddToScheme,
		clusterv1.AddToScheme,
		ipamv1.AddToScheme,
	} {
		if err := add(s); err != nil {
			panic(err)
		}
	}
	return s
}

// newFakeClient returns an in-memory client with status subresources enabled
// for the types whose status the controllers update.
func newFakeClient(objs ...client.Object) client.Client {
	return fake.NewClientBuilder().
		WithScheme(newTestScheme()).
		WithObjects(objs...).
		WithStatusSubresource(
			&infrav1.ScvmmNamePool{},
			&infrav1.ScvmmMachine{},
			&infrav1.ScvmmProvider{},
			&ipamv1.IPAddressClaim{},
		).
		Build()
}

// memWriterAt is an in-memory io.WriterAt that grows on demand, so the
// cloud-init image writers can be tested without any SMB share.
type memWriterAt struct {
	buf []byte
}

func (m *memWriterAt) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative offset %d", off)
	}
	end := int(off) + len(p)
	if end > len(m.buf) {
		m.buf = append(m.buf, make([]byte, end-len(m.buf))...)
	}
	copy(m.buf[off:], p)
	return len(p), nil
}

// failingWriterAt fails every write, to check that writers propagate errors.
type failingWriterAt struct{}

func (failingWriterAt) WriteAt(p []byte, off int64) (int, error) {
	return 0, fmt.Errorf("write failed")
}

// testCloudInitFiles returns files covering a small file, a file spanning
// multiple sectors and a file name that needs more than one VFAT long-name entry.
func testCloudInitFiles() []CloudInitFile {
	return []CloudInitFile{
		{Filename: "meta-data", Contents: []byte("instance-id: vm-1\nhostname: vm-1.example.com\n")},
		{Filename: "user-data", Contents: bytes.Repeat([]byte("#cloud-config\n"), 200)},
		{Filename: "network-config", Contents: []byte("version: 2\n")},
	}
}

func filesByName(files []CloudInitFile) map[string][]byte {
	m := make(map[string][]byte, len(files))
	for _, f := range files {
		m[f.Filename] = f.Contents
	}
	return m
}
