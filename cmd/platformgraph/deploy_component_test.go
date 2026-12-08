// deploy_component_test.go -- the deploy pass applies ONE component shape, a
// local Component whose patch files select Deployments by a label
// (components/utcp-node, design record 2026-12-08-utcp-node-runtime-design),
// and refuses every other shape rather than reading around it.
package main

import (
	"path/filepath"
	"strings"
	"testing"
)

const labelledBase = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: utcp
  labels: {memql/node-type: utcp}
spec:
  selector: {matchLabels: {app: utcp}}
  template:
    metadata: {labels: {app: utcp}}
    spec:
      containers:
        - name: utcp
          ports: [{name: http, containerPort: 8085}]
          env:
            - {name: MEMQL_SERVICE_NAME, value: MemQL}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: agent
  labels: {memql/node-type: agent}
spec:
  selector: {matchLabels: {app: agent}}
  template:
    metadata: {labels: {app: agent}}
    spec:
      containers:
        - name: agent
          env:
            - {name: MEMQL_NODE_TYPE, value: agent}
`

const runtimeComponent = `apiVersion: kustomize.config.k8s.io/v1alpha1
kind: Component
patches:
  - path: pod.yaml
    target: {kind: Deployment, labelSelector: memql/node-type=utcp}
  - path: container.yaml
    target: {kind: Deployment, labelSelector: memql/node-type=utcp}
`

const runtimePod = `apiVersion: apps/v1
kind: Deployment
metadata: {name: placeholder}
spec:
  template:
    spec:
      serviceAccountName: memql-engine
      terminationGracePeriodSeconds: 45
      volumes: [{name: memql-ca, secret: {secretName: memql-ca}}]
`

const runtimeContainer = `- op: add
  path: /spec/template/spec/containers/0/lifecycle
  value: {preStop: {sleep: {seconds: 5}}}
- op: add
  path: /spec/template/spec/containers/0/envFrom
  value:
    - secretRef: {name: memql-secrets}
    - configMapRef: {name: memql-db-pool}
- op: add
  path: /spec/template/spec/containers/0/env/-
  value: {name: MEMQL_NODE_TYPE, value: utcp}
- op: add
  path: /spec/template/spec/containers/0/env/-
  value: {name: MEMQL_IDENTITY_VERIFIER_BASE_URL, value: "https://identity:8085"}
- op: add
  path: /spec/template/spec/containers/0/volumeMounts
  value: [{name: memql-ca, mountPath: /etc/memql/cacerts}]
`

func componentFixture(t *testing.T, component, pod, containerPatch string) string {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "base", "kustomization.yaml"), "resources:\n  - all.yaml\ncomponents:\n  - ../comp\n")
	writeFile(t, filepath.Join(root, "base", "all.yaml"), labelledBase)
	writeFile(t, filepath.Join(root, "comp", "kustomization.yaml"), component)
	writeFile(t, filepath.Join(root, "comp", "pod.yaml"), pod)
	writeFile(t, filepath.Join(root, "comp", "container.yaml"), containerPatch)
	return root
}

func docNamed(t *testing.T, docs []k8sDoc, name string) k8sDoc {
	t.Helper()
	for _, d := range docs {
		if d.Kind == "Deployment" && d.Metadata.Name == name {
			return d
		}
	}
	t.Fatalf("no Deployment %s", name)
	return k8sDoc{}
}

func envOf(d k8sDoc) []string {
	var out []string
	for _, e := range d.Spec.Template.Spec.Containers[0].Env {
		out = append(out, e.Name+"="+e.Value)
	}
	return out
}

func TestReadResourcesAppliesALabelSelectedComponent(t *testing.T) {
	root := componentFixture(t, runtimeComponent, runtimePod, runtimeContainer)
	docs, err := readResources(root, "base")
	if err != nil {
		t.Fatalf("the runtime component was refused: %v", err)
	}

	utcp := docNamed(t, docs, "utcp")
	want := []string{"MEMQL_SERVICE_NAME=MemQL", "MEMQL_NODE_TYPE=utcp", "MEMQL_IDENTITY_VERIFIER_BASE_URL=https://identity:8085"}
	if got := envOf(utcp); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("utcp env = %v, want %v: the component's entries appended after the Deployment's own", got, want)
	}
	from := utcp.Spec.Template.Spec.Containers[0].EnvFrom
	if len(from) != 2 || from[1].ConfigMapRef == nil || from[1].ConfigMapRef.Name != dbPoolConfigMap {
		t.Errorf("utcp envFrom = %+v, want the component's list ending in %s", from, dbPoolConfigMap)
	}

	// A Deployment the selector does not match is untouched.
	if got := envOf(docNamed(t, docs, "agent")); strings.Join(got, " ") != "MEMQL_NODE_TYPE=agent" {
		t.Errorf("agent env = %v: a component selecting memql/node-type=utcp changed a Deployment it does not select", got)
	}
}

func TestApplyComponentRefusesWhatItDoesNotApply(t *testing.T) {
	cases := []struct {
		name                      string
		component, pod, container string
		want                      string
	}{
		{"a resource in the component",
			runtimeComponent + "resources: [extra.yaml]\n", runtimePod, runtimeContainer, "does not apply"},
		{"a target by name",
			strings.ReplaceAll(runtimeComponent, "labelSelector: memql/node-type=utcp", "name: utcp"), runtimePod, runtimeContainer, "does not apply"},
		{"a set-based selector",
			strings.ReplaceAll(runtimeComponent, "memql/node-type=utcp", "memql/node-type in (utcp)"), runtimePod, runtimeContainer, "single key=value"},
		{"a replace operation",
			runtimeComponent, runtimePod, runtimeContainer + "- {op: replace, path: /spec/replicas, value: 3}\n", "add only"},
		{"an add at a recorded path it does not apply",
			runtimeComponent, runtimePod, runtimeContainer + "- {op: add, path: /spec/template/spec/containers/0/ports/-, value: {name: x, containerPort: 1}}\n", "does not apply an add"},
		{"a strategic merge that reaches the containers",
			runtimeComponent, runtimePod + "      containers: [{name: utcp, env: [{name: X, value: y}]}]\n", runtimeContainer, "spec.template.spec.containers"},
		{"a strategic merge that relabels the pod",
			runtimeComponent, strings.Replace(runtimePod, "  template:\n", "  template:\n    metadata: {labels: {x: y}}\n", 1), runtimeContainer, "touches spec.template.spec only"},
		{"not a Component",
			strings.Replace(runtimeComponent, "kind: Component", "kind: Kustomization", 1), runtimePod, runtimeContainer, "not a Component"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := componentFixture(t, tc.component, tc.pod, tc.container)
			_, err := readResources(root, "base")
			if err == nil {
				t.Fatal("accepted; the deploy pass would record a shape the render does not produce")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("refused with %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

// Kustomize refuses an append to an env list the Deployment does not declare,
// so the pass must too, or it would record a render that cannot happen.
func TestApplyComponentRefusesAnEnvAppendWithNoList(t *testing.T) {
	root := componentFixture(t, runtimeComponent, runtimePod, runtimeContainer)
	writeFile(t, filepath.Join(root, "base", "all.yaml"),
		strings.Replace(labelledBase, "          env:\n            - {name: MEMQL_SERVICE_NAME, value: MemQL}\n", "", 1))
	if _, err := readResources(root, "base"); err == nil || !strings.Contains(err.Error(), "does not declare") {
		t.Fatalf("an env append to a container with no env list was not refused: %v", err)
	}
}

func TestReadResourcesRefusesARemoteComponent(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "base", "kustomization.yaml"),
		"resources:\n  - all.yaml\ncomponents:\n  - https://github.com/example/engine//deploy/k8s/components/x?ref=abc\n")
	writeFile(t, filepath.Join(root, "base", "all.yaml"), labelledBase)
	if _, err := readResources(root, "base"); err == nil || !strings.Contains(err.Error(), "remote component") {
		t.Fatalf("a remote component was not refused: %v", err)
	}
}

// The real base: utcp's role, its database mount and the identity address it
// dials all come from components/utcp-node now, and the pass still sees them.
func TestTheBaseRecordsUtcpsRuntimeFromItsComponent(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	docs, err := readResources(root, deployBase)
	if err != nil {
		t.Fatalf("reading the real base: %v", err)
	}
	utcp := docNamed(t, docs, "utcp")
	env := strings.Join(envOf(utcp), " ")
	for _, want := range []string{"MEMQL_NODE_TYPE=utcp", "MEMQL_IDENTITY_VERIFIER_BASE_URL=https://identity:8085"} {
		if !strings.Contains(env, want) {
			t.Errorf("utcp env does not carry %s from the component: %s", want, env)
		}
	}
	var pool bool
	for _, f := range utcp.Spec.Template.Spec.Containers[0].EnvFrom {
		pool = pool || (f.ConfigMapRef != nil && f.ConfigMapRef.Name == dbPoolConfigMap)
	}
	if !pool {
		t.Errorf("utcp does not mount %s from the component, so the graph would lose its connects_to edge", dbPoolConfigMap)
	}
}
