package controllers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	"github.com/pkg/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1 "github.com/willemm/cluster-api-provider-scvmm/api/v1alpha1"
)

// fakeWinrmWorker replaces the WinRM worker pool with a function that answers
// commands directly, so code that talks to SCVMM can be tested without a
// Windows host. It returns a channel with the command lines that were sent.
func fakeWinrmWorker(t *testing.T, handler func(cmd WinrmCommand) WinrmResult) <-chan string {
	t.Helper()
	original := winrmCommandChannel
	ch := make(chan WinrmCommand)
	sent := make(chan string, 100)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for cmd := range ch {
			sent <- string(cmd.input)
			res := handler(cmd)
			winrmReturn(cmd.output, res.stdout, res.stderr, res.err)
		}
	}()
	winrmCommandChannel = ch
	t.Cleanup(func() {
		close(ch)
		<-done
		winrmCommandChannel = original
	})
	return sent
}

func respondWith(stdout string) func(WinrmCommand) WinrmResult {
	return func(WinrmCommand) WinrmResult {
		return WinrmResult{stdout: []byte(stdout)}
	}
}

func TestSendWinrmCommandDecodesVMResult(t *testing.T) {
	g := NewWithT(t)
	sent := fakeWinrmWorker(t, respondWith(`{
		"Name": "vm01",
		"Status": "Running",
		"Id": "11111111-2222-3333-4444-555555555555",
		"CpuCount": 2,
		"Memory": 4096,
		"Tag": "capi",
		"CustomProperty": {"owner": "platform"},
		"NetworkAdapters": [{"IPv4Addresses": ["10.0.0.5"], "IPv4PrefixLengths": [24], "DefaultIPGateways": ["10.0.0.1"]}],
		"VirtualDisks": [{"LUN": 0, "BUS": 0, "Size": 1048576, "MaximumSize": 10737418240, "Path": "C:\\Disks", "Filename": "os.vhdx", "VMHost": "hv01"}],
		"ISOs": [{"Size": 366592, "Filename": "vm01_cloud-init.iso"}],
		"CreationTime": "2024-05-06T07:08:09Z"
	}`))

	vm, err := sendWinrmCommand(logr.Discard(), nil, "GetVM -ID '%s'", "abc")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(<-sent).To(Equal("GetVM -ID 'abc'\n"))

	g.Expect(vm.Name).To(Equal("vm01"))
	g.Expect(vm.Status).To(Equal("Running"))
	g.Expect(vm.CpuCount).To(Equal(2))
	g.Expect(vm.Memory).To(Equal(4096))
	g.Expect(vm.CustomProperty).To(HaveKeyWithValue("owner", "platform"))
	g.Expect(vm.NetworkAdapters).To(HaveLen(1))
	g.Expect(vm.NetworkAdapters[0].IPv4Addresses).To(Equal([]string{"10.0.0.5"}))
	g.Expect(vm.NetworkAdapters[0].DefaultIPGateways).To(Equal([]string{"10.0.0.1"}))
	g.Expect(vm.VirtualDisks).To(HaveLen(1))
	g.Expect(vm.VirtualDisks[0].MaximumSize).To(Equal(int64(10737418240)))
	g.Expect(vm.VirtualDisks[0].Path).To(Equal(`C:\Disks`))
	g.Expect(vm.ISOs).To(HaveLen(1))
	g.Expect(vm.ISOs[0].Filename).To(Equal("vm01_cloud-init.iso"))
	g.Expect(vm.CreationTime.UTC().Year()).To(Equal(2024))
}

func TestSendWinrmCommandScriptError(t *testing.T) {
	g := NewWithT(t)
	fakeWinrmWorker(t, respondWith(`{"Error": "Cannot find VM", "ScriptErrors": "stack"}`))

	_, err := sendWinrmCommand(logr.Discard(), nil, "GetVM -ID 'abc'")
	g.Expect(err).To(HaveOccurred())

	var scriptErr *ScriptError
	g.Expect(errors.As(err, &scriptErr)).To(BeTrue())
	g.Expect(err.Error()).To(Equal("GetVM error: Cannot find VM"))
}

func TestSendWinrmCommandTransportError(t *testing.T) {
	g := NewWithT(t)
	fakeWinrmWorker(t, func(WinrmCommand) WinrmResult {
		return WinrmResult{err: fmt.Errorf("connection refused")}
	})

	_, err := sendWinrmCommand(logr.Discard(), nil, "GetVM -ID 'abc'")
	g.Expect(err).To(MatchError(ContainSubstring("connection refused")))
	g.Expect(err).To(MatchError(ContainSubstring("GetVM")))
}

func TestSendWinrmCommandInvalidOutput(t *testing.T) {
	g := NewWithT(t)
	fakeWinrmWorker(t, func(WinrmCommand) WinrmResult {
		return WinrmResult{stdout: []byte("Warning: not json"), stderr: []byte("boom")}
	})

	_, err := sendWinrmCommand(logr.Discard(), nil, "GetVM -ID 'abc'")
	g.Expect(err).To(MatchError(ContainSubstring("Decode result error")))
	g.Expect(err).To(MatchError(ContainSubstring("Warning: not json")))
}

func TestSendWinrmCommandUsesProviderRef(t *testing.T) {
	g := NewWithT(t)
	var got infrav1.ScvmmProviderReference
	fakeWinrmWorker(t, func(cmd WinrmCommand) WinrmResult {
		got = cmd.providerRef
		return WinrmResult{stdout: []byte(`{}`)}
	})

	ref := &infrav1.ScvmmProviderReference{Name: "prod", Namespace: "capi"}
	_, err := sendWinrmCommand(logr.Discard(), ref, "GetVM")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got).To(Equal(*ref))
}

func TestSendWinrmCommandWithVMIDsResult(t *testing.T) {
	g := NewWithT(t)
	fakeWinrmWorker(t, respondWith(`{"VMIDs": ["id-1", "id-2"]}`))

	res, err := sendWinrmCommandWithErrorResult[VMIDsResult](logr.Discard(), nil, "GetVMIDsByName -VMName '%s'", "vm01")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.VMIDs).To(Equal([]string{"id-1", "id-2"}))

	fakeWinrmWorker(t, respondWith(`{"Error": "nope"}`))
	_, err = sendWinrmCommandWithErrorResult[VMIDsResult](logr.Discard(), nil, "GetVMIDsByName -VMName '%s'", "vm01")
	g.Expect(err).To(HaveOccurred())
}

func TestSendWinrmSpecCommand(t *testing.T) {
	g := NewWithT(t)
	sent := fakeWinrmWorker(t, respondWith(`{"vmName": "vm01", "cpuCount": 4, "hardwareProfile": "Large"}`))

	machine := &infrav1.ScvmmMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "machine-1",
			Annotations: map[string]string{"note": "it's quoted"},
		},
		Spec: infrav1.ScvmmMachineSpec{VMTemplate: "O'Reilly template"},
	}
	res, err := sendWinrmSpecCommand(logr.Discard(), nil, "AddVMSpec", machine)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.VMName).To(Equal("vm01"))
	g.Expect(res.CPUCount).To(Equal(4))
	g.Expect(res.HardwareProfile).To(Equal("Large"))

	// Single quotes in user supplied values must be doubled so they can't terminate the PowerShell string
	cmdline := <-sent
	g.Expect(cmdline).To(HavePrefix("AddVMSpec -spec '"))
	g.Expect(cmdline).To(ContainSubstring("O''Reilly template"))
	g.Expect(cmdline).To(ContainSubstring("it''s quoted"))
	g.Expect(cmdline).NotTo(ContainSubstring("O'Reilly"))
}

func TestSendWinrmSpecCommandScriptError(t *testing.T) {
	g := NewWithT(t)
	fakeWinrmWorker(t, respondWith(`{"Error": "failed", "Message": "something broke"}`))

	_, err := sendWinrmSpecCommand(logr.Discard(), nil, "AddVMSpec", &infrav1.ScvmmMachine{})
	var scriptErr *ScriptError
	g.Expect(errors.As(err, &scriptErr)).To(BeTrue())
}

func TestEscapeSingleQuotes(t *testing.T) {
	g := NewWithT(t)
	g.Expect(escapeSingleQuotes("plain")).To(Equal("plain"))
	g.Expect(escapeSingleQuotes("it's")).To(Equal("it''s"))
	g.Expect(escapeSingleQuotes("'; Remove-Item *; '")).To(Equal("''; Remove-Item *; ''"))
	g.Expect(escapeSingleQuotes("")).To(Equal(""))
}

func TestEscapeSingleQuotesArray(t *testing.T) {
	g := NewWithT(t)
	g.Expect(escapeSingleQuotesArray(nil)).To(Equal(""))
	g.Expect(escapeSingleQuotesArray([]string{"a"})).To(Equal("'a'"))
	g.Expect(escapeSingleQuotesArray([]string{"a", "b'c", "d"})).To(Equal("'a','b''c','d'"))
}

func TestGetFuncScript(t *testing.T) {
	g := NewWithT(t)
	dir := t.TempDir()
	g.Expect(os.WriteFile(filepath.Join(dir, "Alpha.ps1"), []byte("Write-Output 'alpha'\n"), 0o644)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "Beta.ps1"), []byte("Write-Output 'beta'\n"), 0o644)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "ignored.txt"), []byte("not a script"), 0o644)).To(Succeed())
	t.Setenv("SCRIPT_DIR", dir)

	provider := &infrav1.ScvmmProviderSpec{
		Env:            map[string]string{"SCVMM_HOST": "scvmm.example.com"},
		SensitiveEnv:   map[string]string{"SCVMM_PASSWORD": "pa'ss"},
		ExtraFunctions: map[string]string{"Beta": "Write-Output 'override'\n", "Gamma": "Write-Output 'gamma'\n"},
	}
	script, err := getFuncScript(provider)
	g.Expect(err).NotTo(HaveOccurred())
	out := string(script)

	g.Expect(out).To(ContainSubstring("function Alpha {\nWrite-Output 'alpha'\n}"))
	g.Expect(out).To(ContainSubstring("function Gamma {\nWrite-Output 'gamma'\n}"))
	g.Expect(out).To(ContainSubstring("function Beta {\nWrite-Output 'override'\n}"), "provider extra functions override script files")
	g.Expect(out).NotTo(ContainSubstring("Write-Output 'beta'"))
	g.Expect(out).NotTo(ContainSubstring("not a script"))
	g.Expect(out).To(ContainSubstring("${env:SCVMM_HOST} = 'scvmm.example.com'\n"))
	g.Expect(out).To(ContainSubstring("${env:SCVMM_PASSWORD} = 'pa''ss'\n"), "secrets must be escaped")
}

// The controllers call these PowerShell functions by name, so every one of
// them has to ship in scripts/ (which the Dockerfile copies to SCRIPT_DIR).
func TestShippedScriptsCoverControllerCommands(t *testing.T) {
	g := NewWithT(t)
	t.Setenv("SCRIPT_DIR", filepath.Join("..", "..", "scripts"))

	script, err := getFuncScript(&infrav1.ScvmmProviderSpec{})
	g.Expect(err).NotTo(HaveOccurred())

	for _, name := range []string{
		"AddVMSpec", "CreateVM", "ExpandVMDisks", "FindVMByOwner", "GetLibraryShare", "GetVM", "GetVMIDsByName",
		"ReadVM", "RemoveDiskFromVM", "RemovePersistentDisk", "RemoveVM", "SetVMNetwork",
		"SetVMProperties", "StartVM", "ConnectSCVMM",
	} {
		g.Expect(strings.Contains(string(script), "function "+name+" {")).To(BeTrue(), "missing script %s.ps1", name)
	}
}

func TestResultErrors(t *testing.T) {
	g := NewWithT(t)
	g.Expect(VMResult{Error: "vm error"}.GetError()).To(Equal("vm error"))
	g.Expect(VMResult{}.GetError()).To(BeEmpty())
	g.Expect(VMIDsResult{Error: "ids error"}.GetError()).To(Equal("ids error"))
}

func TestGetProviderFromCache(t *testing.T) {
	g := NewWithT(t)
	ref := infrav1.ScvmmProviderReference{Name: "cached", Namespace: "capi"}
	winrmProviders[ref] = &infrav1.ScvmmProvider{Spec: infrav1.ScvmmProviderSpec{ScvmmHost: "scvmm.example.com"}}
	t.Cleanup(func() { delete(winrmProviders, ref) })

	spec, err := getProvider(&ref)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(spec.ScvmmHost).To(Equal("scvmm.example.com"))

	_, err = getProvider(&infrav1.ScvmmProviderReference{Name: "missing", Namespace: "capi"})
	g.Expect(err).To(MatchError(ContainSubstring("capi/missing not found")))

	// A nil reference means the default (empty) provider
	_, err = getProvider(nil)
	g.Expect(err).To(HaveOccurred())
}
