package controllers

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	infrav1 "github.com/willemm/cluster-api-provider-scvmm/api/v1alpha1"
)

// clearProviderEnv makes sure that environment variables of the developer's
// shell don't leak into the provider defaults under test.
func clearProviderEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"SCVMM_HOST", "SCVMM_EXECHOST", "SCVMM_LIBRARY", "SCVMM_USERNAME", "SCVMM_PASSWORD"} {
		t.Setenv(name, "")
	}
}

func newTestProvider(spec infrav1.ScvmmProviderSpec) *infrav1.ScvmmProvider {
	return &infrav1.ScvmmProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "provider", Namespace: "capi"},
		Spec:       spec,
	}
}

var testProviderRef = infrav1.ScvmmProviderReference{Name: "provider", Namespace: "capi"}

func TestProviderDefaults(t *testing.T) {
	ctx := context.Background()

	t.Run("fills in documented defaults", func(t *testing.T) {
		clearProviderEnv(t)
		g := NewWithT(t)
		r := &ScvmmProviderReconciler{Client: newFakeClient(newTestProvider(infrav1.ScvmmProviderSpec{ScvmmHost: "scvmm.example.com"}))}

		p, err := r.getProvider(ctx, testProviderRef)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(p.Spec.ExecHost).To(Equal("scvmm.example.com"), "exec host defaults to the scvmm host")
		g.Expect(p.Spec.CloudInit.LibraryShare).To(Equal(`ISOs\cloud-init`))
	})

	t.Run("falls back to environment variables", func(t *testing.T) {
		clearProviderEnv(t)
		t.Setenv("SCVMM_HOST", "env-scvmm.example.com")
		t.Setenv("SCVMM_EXECHOST", "env-exec.example.com")
		t.Setenv("SCVMM_LIBRARY", `\\lib\share`)
		t.Setenv("SCVMM_USERNAME", "env-user")
		t.Setenv("SCVMM_PASSWORD", "env-pass")
		g := NewWithT(t)
		r := &ScvmmProviderReconciler{Client: newFakeClient(newTestProvider(infrav1.ScvmmProviderSpec{}))}

		p, err := r.getProvider(ctx, testProviderRef)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(p.Spec.ScvmmHost).To(Equal("env-scvmm.example.com"))
		g.Expect(p.Spec.ExecHost).To(Equal("env-exec.example.com"))
		g.Expect(p.Spec.CloudInit.LibraryShare).To(Equal(`\\lib\share`))
		g.Expect(p.Spec.ScvmmUsername).To(Equal("env-user"))
		g.Expect(p.Spec.SensitiveEnv).To(Equal(map[string]string{"SCVMM_USERNAME": "env-user", "SCVMM_PASSWORD": "env-pass"}))
	})

	t.Run("spec values win over the environment", func(t *testing.T) {
		clearProviderEnv(t)
		t.Setenv("SCVMM_HOST", "env-scvmm.example.com")
		t.Setenv("SCVMM_EXECHOST", "env-exec.example.com")
		g := NewWithT(t)
		r := &ScvmmProviderReconciler{Client: newFakeClient(newTestProvider(infrav1.ScvmmProviderSpec{
			ScvmmHost: "spec-scvmm.example.com",
			ExecHosts: []string{"a", "b"},
		}))}

		p, err := r.getProvider(ctx, testProviderRef)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(p.Spec.ScvmmHost).To(Equal("spec-scvmm.example.com"))
		g.Expect(p.Spec.ExecHost).To(BeEmpty(), "explicit exec hosts disable the single exec host default")
		g.Expect(p.Spec.ExecHosts).To(Equal([]string{"a", "b"}))
	})

	t.Run("requires a scvmm host", func(t *testing.T) {
		clearProviderEnv(t)
		g := NewWithT(t)
		r := &ScvmmProviderReconciler{Client: newFakeClient(newTestProvider(infrav1.ScvmmProviderSpec{}))}

		_, err := r.getProvider(ctx, testProviderRef)
		g.Expect(err).To(MatchError(ContainSubstring("missing required value ScvmmHost")))
	})

	t.Run("an empty reference uses the environment only", func(t *testing.T) {
		clearProviderEnv(t)
		t.Setenv("SCVMM_HOST", "env-scvmm.example.com")
		g := NewWithT(t)
		r := &ScvmmProviderReconciler{Client: newFakeClient()}

		p, err := r.getProvider(ctx, infrav1.ScvmmProviderReference{})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(p.Spec.ScvmmHost).To(Equal("env-scvmm.example.com"))
	})
}

func TestProviderCredentialsFromSecret(t *testing.T) {
	ctx := context.Background()
	clearProviderEnv(t)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "capi"},
		Data:       map[string][]byte{"username": []byte(`DOMAIN\svc-capi`), "password": []byte("s3cr3t'quote")},
	}
	spec := infrav1.ScvmmProviderSpec{ScvmmHost: "scvmm.example.com", ScvmmSecret: &corev1.SecretReference{Name: "creds"}}

	t.Run("reads username and password", func(t *testing.T) {
		g := NewWithT(t)
		r := &ScvmmProviderReconciler{Client: newFakeClient(newTestProvider(spec), secret)}

		p, err := r.getProvider(ctx, testProviderRef)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(p.Spec.ScvmmUsername).To(Equal(`DOMAIN\svc-capi`))
		g.Expect(p.Spec.ScvmmPassword).To(Equal("s3cr3t'quote"))
		g.Expect(p.Spec.SensitiveEnv).To(HaveKeyWithValue("SCVMM_PASSWORD", "s3cr3t'quote"))
	})

	t.Run("fails if the secret is missing", func(t *testing.T) {
		g := NewWithT(t)
		r := &ScvmmProviderReconciler{Client: newFakeClient(newTestProvider(spec))}

		_, err := r.getProvider(ctx, testProviderRef)
		g.Expect(err).To(MatchError(ContainSubstring("credential secretref")))
	})
}

func TestProviderReconcileRegistersAndUnregisters(t *testing.T) {
	ctx := context.Background()
	clearProviderEnv(t)
	t.Cleanup(func() { delete(winrmProviders, testProviderRef) })
	g := NewWithT(t)

	provider := newTestProvider(infrav1.ScvmmProviderSpec{ScvmmHost: "scvmm.example.com"})
	provider.Finalizers = []string{"test/keep"}
	c := newFakeClient(provider)
	r := &ScvmmProviderReconciler{Client: c}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "capi", Name: "provider"}}

	_, err := r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(winrmProviders).To(HaveKey(testProviderRef))
	g.Expect(winrmProviders[testProviderRef].Spec.ScvmmHost).To(Equal("scvmm.example.com"))

	// The finalizer keeps the object around with a deletion timestamp
	g.Expect(c.Delete(ctx, provider)).To(Succeed())
	_, err = r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(winrmProviders).NotTo(HaveKey(testProviderRef), "providers that are being deleted are forgotten")
}

func TestProviderReconcileUnregistersDeletedProvider(t *testing.T) {
	ctx := context.Background()
	clearProviderEnv(t)
	t.Cleanup(func() { delete(winrmProviders, testProviderRef) })
	g := NewWithT(t)

	winrmProviders[testProviderRef] = newTestProvider(infrav1.ScvmmProviderSpec{ScvmmHost: "scvmm.example.com"})
	r := &ScvmmProviderReconciler{Client: newFakeClient()}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "capi", Name: "provider"}}

	_, err := r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred(), "a provider that is gone is not an error")
	g.Expect(winrmProviders).NotTo(HaveKey(testProviderRef))
}

func TestProviderReconcileDoesNotRegisterInvalidSpec(t *testing.T) {
	ctx := context.Background()
	clearProviderEnv(t)
	t.Cleanup(func() { delete(winrmProviders, testProviderRef) })
	g := NewWithT(t)

	r := &ScvmmProviderReconciler{Client: newFakeClient(newTestProvider(infrav1.ScvmmProviderSpec{}))}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "capi", Name: "provider"}}

	_, err := r.Reconcile(ctx, req)
	g.Expect(err).To(HaveOccurred())
	g.Expect(winrmProviders).NotTo(HaveKey(testProviderRef))
}
