// Package utcpnode holds the gates for components/utcp-node, the one
// definition of a utcp engine node's runtime (design record
// docs/superpowers/specs/2026-12-08-utcp-node-runtime-design.md).
//
// # What these gates are for
//
// Two kinds of Deployment run the utcp engine binary: the engine's own utcp
// node, and every product backend built on app.Run (memql-meli's
// meli-backend is the first). Both must carry the same runtime -- the
// memql-engine ServiceAccount, memql-secrets, the federation, email and
// package ConfigMaps, the three projected identity tokens, the mesh and
// verifier env. On 2026-12-08 meli-backend crash-looped in production
// because its hand-written pod spec lacked it, and the fix was a hand copy of
// utcp's spec that already differed from it on the day it was written.
//
// The component removes the copy. These gates keep it removed:
//
//  1. base/utcp.yaml writes no runtime of its own, so utcp's runtime is the
//     component's and nothing else. Runtime added to utcp.yaml directly would
//     reach utcp and no product backend, which is the drift this ends.
//  2. A product-shaped Deployment rendered through the component
//     (components/examples/utcp-node-product-backend: a container NOT named
//     utcp, its own env, its own ports) ends up with exactly utcp's runtime.
//  3. Every instance overlay hands the component's runtime to utcp
//     unchanged, so no overlay splits utcp from the product backends.
//  4. Only utcp carries the selector label in the engine's renders, because
//     any other Deployment carrying it would be given MEMQL_NODE_TYPE=utcp.
//
// The product half of the contract lives in the product repo: memql-meli's
// scripts/ci/product-overlay.py holds its rendered backend to the engine's
// rendered utcp at the engine commit its binary is built from.
package utcpnode

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// utcpOwnEnv is the env base/utcp.yaml may write for itself, each with the
// reason it is utcp's choice rather than runtime. Anything else in its env is
// runtime and belongs in the component, where product backends get it too.
var utcpOwnEnv = map[string]string{
	"MEMQL_SERVICE_NAME":   "the service's own name (a product backend names itself)",
	"MEMQL_UTCP_HTTP_ADDR": "utcp's listen port, tied to its containerPort and Service port 8090 (a product backend serves its own port)",
	"MEMQL_IDENTITY_VERIFIER_EXPECTED_ISSUER": "a placeholder so the base renders on its own; " +
		"components/domain-derive deletes it in the instance overlays, and a product backend never carries it",
}

// instanceSettings is the ConfigMap an instance delivers to every engine node
// after the component's envFrom (components/domain-derive, components/tenant,
// a product's own patch). It is deliberately not part of the component.
const instanceSettings = "memql-domain"

// selectorLabel is the label the component's patches target.
const selectorLabel = "memql/node-type"

func repoRoot(t *testing.T) string {
	t.Helper()
	_, self, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) failed")
	}
	// .../deploy/k8s/components/utcp-node/component_test.go -> repo root
	return filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(self)))))
}

func k8sPath(t *testing.T, parts ...string) string {
	t.Helper()
	return filepath.Join(append([]string{repoRoot(t), "deploy", "k8s"}, parts...)...)
}

// build renders a kustomization directory, returning the output and the error
// rather than failing, so a test can assert that a build is refused.
func build(t *testing.T, dir string) (string, error) {
	t.Helper()
	for _, cmd := range [][]string{
		{"kustomize", "build", dir},
		{"kubectl", "kustomize", dir},
	} {
		if _, err := exec.LookPath(cmd[0]); err != nil {
			continue
		}
		out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput()
		return string(out), err
	}
	t.Skip("neither kustomize nor kubectl is installed; cannot render")
	return "", nil
}

func render(t *testing.T, dir string) string {
	t.Helper()
	out, err := build(t, dir)
	if err != nil {
		t.Fatalf("rendering %s failed: %v\n%s", dir, err, out)
	}
	return out
}

// object is one decoded YAML document. Decoding generically, rather than into
// a struct, keeps every field a struct would forget in the comparison.
type object = map[string]any

func decodeAll(t *testing.T, text string) []object {
	t.Helper()
	var out []object
	dec := yaml.NewDecoder(strings.NewReader(text))
	for {
		var o object
		if err := dec.Decode(&o); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decoding YAML: %v", err)
		}
		if o != nil {
			out = append(out, o)
		}
	}
	return out
}

func get(o any, path ...string) any {
	for _, p := range path {
		m, ok := o.(object)
		if !ok {
			return nil
		}
		o = m[p]
	}
	return o
}

func list(o any) []any {
	l, _ := o.([]any)
	return l
}

func deployments(t *testing.T, text string) map[string]object {
	t.Helper()
	out := map[string]object{}
	for _, o := range decodeAll(t, text) {
		if o["kind"] == "Deployment" {
			name, _ := get(o, "metadata", "name").(string)
			out[name] = o
		}
	}
	if len(out) == 0 {
		t.Fatal("no Deployments in the rendered stream")
	}
	return out
}

func deployment(t *testing.T, text, name string) object {
	t.Helper()
	d, ok := deployments(t, text)[name]
	if !ok {
		t.Fatalf("no Deployment %q in the render", name)
	}
	return d
}

func podSpec(d object) object {
	s, _ := get(d, "spec", "template", "spec").(object)
	return s
}

func container0(t *testing.T, d object) object {
	t.Helper()
	cs := list(podSpec(d)["containers"])
	if len(cs) == 0 {
		t.Fatalf("Deployment %v has no containers", get(d, "metadata", "name"))
	}
	c, _ := cs[0].(object)
	return c
}

func entryName(e any) string {
	n, _ := get(e, "name").(string)
	return n
}

func envNames(t *testing.T, d object) []string {
	t.Helper()
	var names []string
	for _, e := range list(container0(t, d)["env"]) {
		names = append(names, entryName(e))
	}
	return names
}

func configMapOrSecret(e any) string {
	if n, ok := get(e, "configMapRef", "name").(string); ok {
		return n
	}
	n, _ := get(e, "secretRef", "name").(string)
	return n
}

// nodeRuntime is every field the component owns, as one Deployment carries
// it. The consumer's own env entries and the instance settings are left out:
// those are not the component's, and they differ by design.
type nodeRuntime struct {
	ServiceAccountName            any
	TerminationGracePeriodSeconds any
	Volumes                       []any
	Lifecycle                     any
	EnvFrom                       []any
	Env                           []any
	VolumeMounts                  []any
}

func runtimeOf(t *testing.T, d object, ownEnv []string) nodeRuntime {
	t.Helper()
	own := map[string]bool{}
	for _, n := range ownEnv {
		own[n] = true
	}
	spec := podSpec(d)
	c := container0(t, d)
	r := nodeRuntime{
		ServiceAccountName:            spec["serviceAccountName"],
		TerminationGracePeriodSeconds: spec["terminationGracePeriodSeconds"],
		Volumes:                       list(spec["volumes"]),
		Lifecycle:                     c["lifecycle"],
		VolumeMounts:                  list(c["volumeMounts"]),
	}
	for _, e := range list(c["envFrom"]) {
		if configMapOrSecret(e) != instanceSettings {
			r.EnvFrom = append(r.EnvFrom, e)
		}
	}
	for _, e := range list(c["env"]) {
		if !own[entryName(e)] {
			r.Env = append(r.Env, e)
		}
	}
	return r
}

// sourceDeployment decodes a resource file as its author wrote it, before any
// component touched it.
func sourceDeployment(t *testing.T, path string) object {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range decodeAll(t, string(raw)) {
		if o["kind"] == "Deployment" {
			return o
		}
	}
	t.Fatalf("no Deployment in %s", path)
	return nil
}

func dump(v any) string {
	b, err := yaml.Marshal(v)
	if err != nil {
		return err.Error()
	}
	return string(b)
}

func utcpSource(t *testing.T) object {
	return sourceDeployment(t, k8sPath(t, "base", "utcp.yaml"))
}

// componentRuntime is the runtime the component gives utcp in the base, the
// reference every other render is held to.
func componentRuntime(t *testing.T) nodeRuntime {
	t.Helper()
	utcp := deployment(t, render(t, k8sPath(t, "base")), "utcp")
	return runtimeOf(t, utcp, envNames(t, utcpSource(t)))
}

// GATE 1. utcp's runtime can only come from the component.
func TestUtcpWritesNoRuntimeOfItsOwn(t *testing.T) {
	d := utcpSource(t)
	spec := podSpec(d)
	for _, field := range []string{"serviceAccountName", "terminationGracePeriodSeconds", "volumes"} {
		if _, ok := spec[field]; ok {
			t.Errorf("base/utcp.yaml sets %s in its pod spec. It is runtime: move it to "+
				"deploy/k8s/components/utcp-node, where every product backend gets it too", field)
		}
	}
	c := container0(t, d)
	for _, field := range []string{"envFrom", "volumeMounts", "lifecycle"} {
		if _, ok := c[field]; ok {
			t.Errorf("base/utcp.yaml sets %s on its container. It is runtime: move it to "+
				"deploy/k8s/components/utcp-node, where every product backend gets it too", field)
		}
	}
	names := envNames(t, d)
	if len(names) == 0 {
		t.Error("base/utcp.yaml declares no env. The component appends the runtime env to the " +
			"container's own list, and the build fails when there is none")
	}
	for _, n := range names {
		if _, ok := utcpOwnEnv[n]; !ok {
			t.Errorf("base/utcp.yaml sets env %s. Either it is runtime, and belongs in "+
				"deploy/k8s/components/utcp-node/patches/container.yaml so product backends get it "+
				"too, or it is utcp's own choice, and belongs in utcpOwnEnv here with the reason", n)
		}
	}
}

// GATE 2. A product backend rendered through the component carries exactly
// utcp's runtime, whatever its container is called.
func TestAProductBackendGetsUtcpsRuntime(t *testing.T) {
	example := k8sPath(t, "components", "examples", "utcp-node-product-backend")
	source := sourceDeployment(t, filepath.Join(example, "backend.yaml"))
	ownEnv := envNames(t, source)
	backend := deployment(t, render(t, example), "product-backend")

	want := componentRuntime(t)
	got := runtimeOf(t, backend, ownEnv)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the product backend's runtime differs from utcp's.\n--- product backend\n%s--- utcp\n%s",
			dump(got), dump(want))
	}

	c := container0(t, backend)
	if c["name"] != "backend" {
		t.Errorf("container 0 is named %v, want backend: the component must not rename or add containers", c["name"])
	}
	if n := len(list(podSpec(backend)["containers"])); n != 1 {
		t.Errorf("%d containers, want 1: a strategic merge naming utcp would have added one", n)
	}
	// The product's own env stays, first and unchanged.
	gotEnv := envNames(t, backend)
	if len(gotEnv) < len(ownEnv) || !reflect.DeepEqual(gotEnv[:len(ownEnv)], ownEnv) {
		t.Errorf("the product's own env did not survive at the head of the list: got %v, want it to start with %v", gotEnv, ownEnv)
	}
	// The instance settings, appended after the component as the example's
	// header prescribes, land last.
	envFrom := list(c["envFrom"])
	if len(envFrom) == 0 || configMapOrSecret(envFrom[len(envFrom)-1]) != instanceSettings {
		t.Errorf("%s is not the last envFrom entry; a patch in the consuming kustomization must run after the component.\n%s",
			instanceSettings, dump(envFrom))
	}
}

// GATE 3. Every instance overlay hands utcp the component's runtime
// unchanged. An overlay may ADD to utcp (the local overlay adds a capture
// mail transport and the front door's CA); one that replaced a runtime value
// would split utcp from every product backend.
func TestEveryOverlayHandsUtcpTheComponentsRuntime(t *testing.T) {
	want := componentRuntime(t)
	ownEnv := envNames(t, utcpSource(t))
	for _, overlay := range []string{"local", "cloud", "cloud-entry"} {
		t.Run(overlay, func(t *testing.T) {
			utcp := deployment(t, render(t, k8sPath(t, "overlays", overlay)), "utcp")
			got := runtimeOf(t, utcp, ownEnv)
			if !reflect.DeepEqual(got.ServiceAccountName, want.ServiceAccountName) ||
				!reflect.DeepEqual(got.TerminationGracePeriodSeconds, want.TerminationGracePeriodSeconds) ||
				!reflect.DeepEqual(got.Lifecycle, want.Lifecycle) {
				t.Errorf("serviceAccountName, terminationGracePeriodSeconds or lifecycle differ from the component's:\n%s", dump(got))
			}
			for _, field := range []struct {
				name      string
				got, want []any
			}{
				{"volumes", got.Volumes, want.Volumes},
				{"envFrom", got.EnvFrom, want.EnvFrom},
				{"env", got.Env, want.Env},
				{"volumeMounts", got.VolumeMounts, want.VolumeMounts},
			} {
				for _, w := range field.want {
					if !containsEqual(field.got, w) {
						t.Errorf("%s: the component's entry is missing or changed in this overlay:\n%s", field.name, dump(w))
					}
				}
			}
			if len(got.EnvFrom) < len(want.EnvFrom) || !reflect.DeepEqual(got.EnvFrom[:len(want.EnvFrom)], want.EnvFrom) {
				t.Errorf("envFrom: the component's entries are not first, in order; a later source would beat an earlier one:\n%s", dump(got.EnvFrom))
			}
		})
	}
}

func containsEqual(l []any, want any) bool {
	for _, e := range l {
		if reflect.DeepEqual(e, want) {
			return true
		}
	}
	return false
}

// GATE 4. The component selects by label, so the label is the blast radius.
func TestOnlyUtcpCarriesTheSelectorLabel(t *testing.T) {
	for _, dir := range []string{"base", "overlays/local", "overlays/cloud", "overlays/cloud-entry"} {
		t.Run(dir, func(t *testing.T) {
			var selected []string
			for name, d := range deployments(t, render(t, k8sPath(t, dir))) {
				if get(d, "metadata", "labels", selectorLabel) == "utcp" {
					selected = append(selected, name)
				}
			}
			if len(selected) != 1 || selected[0] != "utcp" {
				t.Errorf("Deployments labelled %s=utcp: %v, want only [utcp]. Every one of them is given "+
					"the utcp runtime, MEMQL_NODE_TYPE=utcp included", selectorLabel, selected)
			}
		})
	}
}

// The runtime carries what a product backend needs to boot and to act as the
// cluster. Each entry is something the 2026-12-08 incident, or the vendor
// doors, showed a node cannot do without.
func TestTheRuntimeCarriesWhatABackendNeeds(t *testing.T) {
	r := componentRuntime(t)
	if r.ServiceAccountName != "memql-engine" {
		t.Errorf("serviceAccountName = %v, want memql-engine: the subject the vendors federate and the engine's RBAC binds", r.ServiceAccountName)
	}
	sources := map[string]bool{}
	for _, e := range r.EnvFrom {
		sources[configMapOrSecret(e)] = true
	}
	for name, why := range map[string]string{
		"memql-secrets":              "the master key, the database DSNs and the identity material",
		"memql-email-installation":   "the mail sender; an install that must deliver mail refuses to boot without one (memql#4477)",
		"memql-anthropic-federation": "the Anthropic federation ids",
		"memql-openai-federation":    "the OpenAI federation ids",
		"memql-db-pool":              "the bounded Postgres pool that keeps the mesh under max_connections",
	} {
		if !sources[name] {
			t.Errorf("envFrom does not name %s: %s", name, why)
		}
	}
	audiences := map[string]bool{}
	volumes := map[string]bool{}
	for _, v := range r.Volumes {
		volumes[entryName(v)] = true
		for _, s := range list(get(v, "projected", "sources")) {
			if a, ok := get(s, "serviceAccountToken", "audience").(string); ok {
				audiences[a] = true
			}
		}
	}
	for audience, why := range map[string]string{
		"api://AzureADTokenExchange": "the email pack's Azure Communication Services token",
		"https://api.anthropic.com":  "the Anthropic federation token",
		"https://api.openai.com/v1":  "the OpenAI federation token",
	} {
		if !audiences[audience] {
			t.Errorf("no projected token for audience %s: %s", audience, why)
		}
	}
	for _, v := range []string{"package-config", "memql-ca"} {
		if !volumes[v] {
			t.Errorf("no %s volume", v)
		}
	}
	// MEMQL_NODE_ADDRESS expands $(POD_IP), which Kubernetes resolves only
	// from an EARLIER entry.
	pos := map[string]int{}
	for i, e := range r.Env {
		if _, dup := pos[entryName(e)]; dup {
			t.Errorf("env %s is appended twice", entryName(e))
		}
		pos[entryName(e)] = i
	}
	if pip, ok := pos["POD_IP"]; !ok || pip > pos["MEMQL_NODE_ADDRESS"] {
		t.Errorf("POD_IP must come before MEMQL_NODE_ADDRESS, which expands it: %v", pos)
	}
}

// A consumer that declares no env list is refused at build time, loudly,
// rather than rendered with its runtime env silently missing.
func TestAConsumerWithNoEnvListIsRefused(t *testing.T) {
	// Both sides resolved: the macOS temp dir is reached through a symlink,
	// and kustomize resolves the relative path from the real directory.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target, err := filepath.EvalSymlinks(k8sPath(t, "components", "utcp-node"))
	if err != nil {
		t.Fatal(err)
	}
	component, err := filepath.Rel(dir, target)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("kustomization.yaml", "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"+
		"resources: [backend.yaml]\ncomponents: ["+filepath.ToSlash(component)+"]\n")
	write("backend.yaml", `apiVersion: apps/v1
kind: Deployment
metadata:
  name: no-env
  labels: { memql/node-type: utcp }
spec:
  selector: { matchLabels: { app: no-env } }
  template:
    metadata: { labels: { app: no-env } }
    spec:
      containers:
        - { name: backend, image: no-env }
`)
	out, err := build(t, dir)
	if err == nil {
		t.Fatalf("a Deployment with no env list rendered through the component; want a build error.\n%s", out)
	}
	if !strings.Contains(out, "/spec/template/spec/containers/0/env/-") {
		t.Errorf("the refusal does not name the env path a consumer must declare:\n%s", out)
	}
}
