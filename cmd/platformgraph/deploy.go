package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/znasllc-io/memql/component/architecture/model"
	"github.com/znasllc-io/memql/component/node"
)

// The deploy pass reads the engine's deployment SHAPE: deploy/k8s/base, which
// every overlay composes, plus the engine-bff component, which engine-only
// overlays add (the bff lives in a component so a product cluster can bring
// its own). Values an overlay changes -- replicas, images, domains -- are not
// the shape and are not recorded.
//
// A Deployment runs one of two things, and the pass records which. Most run a
// NODE ROLE: MEMQL_NODE_TYPE names it, and the role's runs_on edge points at the
// Deployment. One may run a SUBCOMMAND of the engine binary instead --
// `command: ["/app/memql", "<subcommand>"]`, the way the error pages run
// `memql error-pages` on the edge image -- which never joins the mesh and so has
// no role to run: it is recorded as a Deployment carrying a `subcommand`
// attribute and no runs_on edge. Giving the error pages MEMQL_NODE_TYPE=edge to
// satisfy the pass would put a second edge in the graph. A Deployment may also explicitly identify its web client in the pod labels.
// This serves a browser bundle and has no engine role.
//
// The error pages themselves are NOT in the graph. They live in
// deploy/k8s/components/error-pages, which only the ingress-nginx overlays
// (cloud, cloud-entry) compose, and this pass reads the common client and engine components,
// the shape every engine overlay shares. The rule above stands for any base
// Deployment that runs a subcommand.
//
// NOT RENDERED BY kustomize, deliberately. The render gates under
// deploy/k8s/overlays shell out to kustomize or kubectl and SKIP when neither
// is installed; a generator whose output decided a drift gate cannot skip, and
// cannot depend on which renderer version is on PATH. The base and the
// component are resource lists with only a namespace and labels on top, which
// change nothing recorded here -- so reading the resources directly is the
// render, and readKustomization REFUSES any other key (a patch, an image
// override) rather than silently reading around it.
//
// ONE EXCEPTION, applied rather than refused: a local Component the base lists
// under `components:` whose patches select Deployments by label
// (components/utcp-node, the utcp node runtime a product backend consumes
// too; design record 2026-12-08-utcp-node-runtime-design). It carries utcp's
// MEMQL_NODE_TYPE, its memql-db-pool mount and the identity address it dials,
// all recorded here, so reading around it would drop utcp's runs_on,
// connects_to and dials edges. applyComponent applies exactly the operations
// that component uses and refuses every other one, so the rule above still
// holds for anything it does not understand.
var (
	deployBase      = filepath.Join("deploy", "k8s", "base")
	deployEngineBFF = filepath.Join("deploy", "k8s", "components", "engine-bff")
)

// dbPoolConfigMap is the ConfigMap every database-connecting node mounts
// (deploy/k8s/base/db-pool-config.yaml): a Deployment that mounts it connects
// to the database, which is the only statement the base makes about one.
const dbPoolConfigMap = "memql-db-pool"

type kustomization struct {
	APIVersion string    `yaml:"apiVersion"`
	Kind       string    `yaml:"kind"`
	Namespace  string    `yaml:"namespace"`
	Resources  []string  `yaml:"resources"`
	Components []string  `yaml:"components"`
	Labels     yaml.Node `yaml:"labels"`
}

// readKustomization reads dir's kustomization.yaml, refusing any key outside
// the recorded set: those are what would make reading the resources directly
// differ from rendering them.
func readKustomization(root, dir string) (*kustomization, error) {
	raw, err := os.ReadFile(filepath.Join(root, dir, "kustomization.yaml"))
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var k kustomization
	if err := dec.Decode(&k); err != nil {
		return nil, fmt.Errorf("%s/kustomization.yaml uses something the deploy pass does not render "+
			"(it reads resources, components, namespace and labels only): %w", dir, err)
	}
	return &k, nil
}

type envVar struct {
	Name  string `yaml:"name"`
	Value string `yaml:"value"`
}

type envFromSource struct {
	ConfigMapRef *struct {
		Name string `yaml:"name"`
	} `yaml:"configMapRef"`
}

type container struct {
	Name    string   `yaml:"name"`
	Command []string `yaml:"command"`
	Ports   []struct {
		Name          string `yaml:"name"`
		ContainerPort int    `yaml:"containerPort"`
	} `yaml:"ports"`
	Env     []envVar        `yaml:"env"`
	EnvFrom []envFromSource `yaml:"envFrom"`
}

// k8sDoc is the slice of a manifest the pass reads. Selector is a node because
// it has two shapes: a Service's is a label map, a Deployment's wraps one in
// matchLabels.
type k8sDoc struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name   string            `yaml:"name"`
		Labels map[string]string `yaml:"labels"`
	} `yaml:"metadata"`
	Spec struct {
		Selector yaml.Node `yaml:"selector"`
		Ports    []struct {
			Name string `yaml:"name"`
			Port int    `yaml:"port"`
		} `yaml:"ports"`
		Template struct {
			Metadata struct {
				Labels map[string]string `yaml:"labels"`
			} `yaml:"metadata"`
			Spec struct {
				Containers []container `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

// readResources decodes every document of every resource dir lists.
func readResources(root, dir string) ([]k8sDoc, error) {
	k, err := readKustomization(root, dir)
	if err != nil {
		return nil, err
	}
	var docs []k8sDoc
	for _, res := range k.Resources {
		if !strings.HasSuffix(res, ".yaml") {
			return nil, fmt.Errorf("%s lists %q, which is not a manifest file; the deploy pass reads files only", dir, res)
		}
		raw, err := os.ReadFile(filepath.Join(root, dir, res))
		if err != nil {
			return nil, err
		}
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		for {
			var d k8sDoc
			err := dec.Decode(&d)
			if errors.Is(err, io.EOF) {
				break
			}
			// Fatal, not a break: stopping at a bad document would record a
			// truncated prefix of the deployment and call it the shape.
			if err != nil {
				return nil, fmt.Errorf("%s/%s: document %d: %w", dir, res, len(docs)+1, err)
			}
			if d.Kind != "" {
				docs = append(docs, d)
			}
		}
	}
	// Kustomize applies a kustomization's components after its resources.
	for _, comp := range k.Components {
		if strings.Contains(comp, "://") || strings.HasPrefix(comp, "github.com/") {
			return nil, fmt.Errorf("%s lists the remote component %q; the deploy pass reads local files only", dir, comp)
		}
		if err := applyComponent(root, filepath.Join(dir, comp), docs); err != nil {
			return nil, err
		}
	}
	return docs, nil
}

// componentKustomization is the one Component shape the deploy pass applies:
// patch files whose target is Deployments carrying one label. A resource, a
// generator, an inline patch or a target by name is refused by KnownFields,
// for the reason readKustomization refuses a patch.
type componentKustomization struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Patches    []struct {
		Path   string `yaml:"path"`
		Target struct {
			Kind          string `yaml:"kind"`
			LabelSelector string `yaml:"labelSelector"`
		} `yaml:"target"`
	} `yaml:"patches"`
}

// Container fields a component may set that nothing here records, so applying
// them changes nothing in the graph. A path not on this list and not handled
// below is refused rather than skipped.
var unrecordedContainerPaths = map[string]bool{
	"/spec/template/spec/containers/0/lifecycle":    true,
	"/spec/template/spec/containers/0/volumeMounts": true,
}

// Pod-spec fields a strategic-merge patch may set that nothing here records.
var unrecordedPodFields = map[string]bool{
	"serviceAccountName":            true,
	"terminationGracePeriodSeconds": true,
	"volumes":                       true,
}

// applyComponent applies the component at dir to the Deployments in docs that
// its patch targets select, the way kustomize would for the operations it
// understands, and refuses the rest.
func applyComponent(root, dir string, docs []k8sDoc) error {
	raw, err := os.ReadFile(filepath.Join(root, dir, "kustomization.yaml"))
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var k componentKustomization
	if err := dec.Decode(&k); err != nil {
		return fmt.Errorf("%s/kustomization.yaml uses something the deploy pass does not apply "+
			"(it applies patch files targeting Deployments by one label): %w", dir, err)
	}
	if k.Kind != "Component" {
		return fmt.Errorf("%s is listed under components: but is a %q, not a Component", dir, k.Kind)
	}
	for _, p := range k.Patches {
		if p.Target.Kind != "Deployment" {
			return fmt.Errorf("%s: patch %s targets kind %q; the deploy pass applies Deployment patches only", dir, p.Path, p.Target.Kind)
		}
		key, value, ok := strings.Cut(p.Target.LabelSelector, "=")
		if !ok || key == "" || value == "" || strings.ContainsAny(p.Target.LabelSelector, ",!() ") || strings.Contains(value, "=") {
			return fmt.Errorf("%s: patch %s selects %q; the deploy pass applies a single key=value label selector only", dir, p.Path, p.Target.LabelSelector)
		}
		body, err := os.ReadFile(filepath.Join(root, dir, p.Path))
		if err != nil {
			return err
		}
		var patch yaml.Node
		if err := yaml.Unmarshal(body, &patch); err != nil {
			return fmt.Errorf("%s/%s: %w", dir, p.Path, err)
		}
		if patch.Kind != yaml.DocumentNode || len(patch.Content) != 1 {
			return fmt.Errorf("%s/%s is not a single YAML document", dir, p.Path)
		}
		for i := range docs {
			d := &docs[i]
			if d.Kind != "Deployment" || d.Metadata.Labels[key] != value {
				continue
			}
			if err := applyPatch(d, patch.Content[0]); err != nil {
				return fmt.Errorf("%s/%s on Deployment %s: %w", dir, p.Path, d.Metadata.Name, err)
			}
		}
	}
	return nil
}

// applyPatch applies one patch document: a JSON 6902 operation list, or a
// strategic merge that touches only pod fields nothing here records.
func applyPatch(d *k8sDoc, patch *yaml.Node) error {
	switch patch.Kind {
	case yaml.SequenceNode:
		for _, opNode := range patch.Content {
			var op struct {
				Op    string    `yaml:"op"`
				Path  string    `yaml:"path"`
				Value yaml.Node `yaml:"value"`
			}
			if err := opNode.Decode(&op); err != nil {
				return err
			}
			if op.Op != "add" {
				return fmt.Errorf("the deploy pass applies JSON 6902 add only, not %q", op.Op)
			}
			containers := d.Spec.Template.Spec.Containers
			if len(containers) == 0 {
				return fmt.Errorf("%s has no container 0", op.Path)
			}
			c := &containers[0]
			switch {
			case op.Path == "/spec/template/spec/containers/0/env/-":
				// Kustomize refuses an append to a list that is absent; so does this.
				if c.Env == nil {
					return fmt.Errorf("appends to an env list container 0 does not declare")
				}
				var e envVar
				if err := op.Value.Decode(&e); err != nil {
					return err
				}
				c.Env = append(c.Env, e)
			case op.Path == "/spec/template/spec/containers/0/envFrom":
				var from []envFromSource
				if err := op.Value.Decode(&from); err != nil {
					return err
				}
				c.EnvFrom = from
			case unrecordedContainerPaths[op.Path]:
			default:
				return fmt.Errorf("the deploy pass does not apply an add at %s", op.Path)
			}
		}
		return nil
	case yaml.MappingNode:
		var smp struct {
			APIVersion string `yaml:"apiVersion"`
			Kind       string `yaml:"kind"`
			Metadata   struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
			Spec struct {
				Template struct {
					Spec map[string]yaml.Node `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		if err := enc.Encode(patch); err != nil {
			return err
		}
		dec := yaml.NewDecoder(&buf)
		dec.KnownFields(true)
		if err := dec.Decode(&smp); err != nil {
			return fmt.Errorf("a strategic merge the deploy pass applies touches spec.template.spec only: %w", err)
		}
		for field := range smp.Spec.Template.Spec {
			if !unrecordedPodFields[field] {
				return fmt.Errorf("a strategic merge sets spec.template.spec.%s, which the deploy pass does not apply", field)
			}
		}
		return nil
	default:
		return fmt.Errorf("a patch is a JSON 6902 list or a strategic-merge object")
	}
}

func selectorLabels(kind string, n yaml.Node) (map[string]string, error) {
	var out map[string]string
	if n.Kind == 0 {
		return nil, nil
	}
	if kind == "Deployment" {
		var s struct {
			MatchLabels map[string]string `yaml:"matchLabels"`
		}
		if err := n.Decode(&s); err != nil {
			return nil, err
		}
		return s.MatchLabels, nil
	}
	if err := n.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// addressRe finds a `<host>:<port>` in an env value, bare or inside a URL.
var addressRe = regexp.MustCompile(`(?:^|[=,/\s])([a-z0-9]([-a-z0-9]*[a-z0-9])?):([0-9]+)`)

type deployment struct {
	name     string
	nodeType string
	// subcommand is the engine-binary subcommand a Deployment with no node role
	// runs (`memql error-pages`); empty for a Deployment that runs a role.
	subcommand string
	labels     map[string]string
	ports      []string
	dials      map[string]map[string]string // k8sService name -> {env, port}
	database   bool
}

type k8sService struct {
	name     string
	selector map[string]string
	ports    []string
}

func portList(name string, port int) string { return name + ":" + strconv.Itoa(port) }

func deployPass(b *builder, root string) error {
	var docs []k8sDoc
	for _, dir := range []string{deployBase, deployEngineBFF} {
		d, err := readResources(root, dir)
		if err != nil {
			return err
		}
		docs = append(docs, d...)
	}

	var deps []deployment
	var svcs []k8sService
	for _, d := range docs {
		switch d.Kind {
		case "Deployment":
			dep := deployment{name: d.Metadata.Name, labels: d.Spec.Template.Metadata.Labels, dials: map[string]map[string]string{}}
			for _, c := range d.Spec.Template.Spec.Containers {
				for _, p := range c.Ports {
					dep.ports = append(dep.ports, portList(p.Name, p.ContainerPort))
				}
				for _, e := range c.Env {
					if e.Name == "MEMQL_NODE_TYPE" {
						dep.nodeType = e.Value
					}
				}
				if sub, ok := engineSubcommand(c.Command); ok {
					dep.subcommand = sub
				}
				for _, ef := range c.EnvFrom {
					if ef.ConfigMapRef != nil && ef.ConfigMapRef.Name == dbPoolConfigMap {
						dep.database = true
					}
				}
			}
			deps = append(deps, dep)
		case "Service":
			sel, err := selectorLabels("Service", d.Spec.Selector)
			if err != nil {
				return fmt.Errorf("Service %s selector: %w", d.Metadata.Name, err)
			}
			s := k8sService{name: d.Metadata.Name, selector: sel}
			for _, p := range d.Spec.Ports {
				s.ports = append(s.ports, portList(p.Name, p.Port))
			}
			svcs = append(svcs, s)
		}
	}
	if len(deps) == 0 || len(svcs) == 0 {
		return fmt.Errorf("the deploy base declares %d Deployments and %d Services", len(deps), len(svcs))
	}

	// dials needs every Service name first: an env value names one.
	known := map[string]bool{}
	for _, s := range svcs {
		known[s.name] = true
	}
	for i := range deps {
		for _, doc := range docs {
			if doc.Kind != "Deployment" || doc.Metadata.Name != deps[i].name {
				continue
			}
			for _, c := range doc.Spec.Template.Spec.Containers {
				for _, e := range c.Env {
					for _, m := range addressRe.FindAllStringSubmatch(e.Value, -1) {
						host, port := m[1], m[3]
						if !known[host] {
							continue
						}
						if _, seen := deps[i].dials[host]; !seen {
							deps[i].dials[host] = map[string]string{"env": e.Name, "port": port}
						}
					}
				}
			}
		}
	}

	hasDatabase := false
	for _, dep := range deps {
		hasDatabase = hasDatabase || dep.database
	}
	if hasDatabase {
		b.node(model.DatabaseID("primary"), model.PlatformDatabase, "database", map[string]string{
			"source": "the overlay's database component; the base names it through " + dbPoolConfigMap,
		})
	}
	for _, s := range svcs {
		sort.Strings(s.ports)
		b.node(model.K8sServiceID(s.name), model.PlatformK8sService, s.name, map[string]string{"ports": strings.Join(s.ports, ",")})
	}
	for _, dep := range deps {
		sort.Strings(dep.ports)
		attrs := map[string]string{
			"ports":      strings.Join(dep.ports, ","),
			"nodeType":   dep.nodeType,
			"subcommand": dep.subcommand,
		}
		if dep.labels["app.kubernetes.io/component"] == "web-client" {
			client := dep.labels["app.kubernetes.io/name"]
			if client == "" || dep.nodeType != "" || dep.subcommand != "" {
				return fmt.Errorf("web client Deployment %s must identify its app and run independently of the engine", dep.name)
			}
			attrs["client"] = client
		}
		b.node(model.DeploymentID(dep.name), model.PlatformDeployment, dep.name, attrs)
		if dep.nodeType == "" && dep.subcommand == "" && attrs["client"] == "" {
			return fmt.Errorf("Deployment %s sets no MEMQL_NODE_TYPE and runs no engine subcommand, so nothing says what it runs", dep.name)
		}
		if dep.nodeType != "" && dep.subcommand != "" {
			return fmt.Errorf("Deployment %s sets MEMQL_NODE_TYPE=%q and runs `memql %s`: the command runs the subcommand and the role is never started, so a runs_on edge from %s would be false; set one or the other", dep.name, dep.nodeType, dep.subcommand, dep.nodeType)
		}
		if dep.nodeType != "" {
			if _, ok := node.RoleFor(node.NodeType(dep.nodeType)); !ok {
				return fmt.Errorf("Deployment %s runs MEMQL_NODE_TYPE=%q, which is not a role in component/node/roles.go", dep.name, dep.nodeType)
			}
			b.edge(model.ServiceID(dep.nodeType), model.DeploymentID(dep.name), model.PlatformRunsOn, nil)
		}
		if dep.database {
			b.edge(model.DeploymentID(dep.name), model.DatabaseID("primary"), model.PlatformConnectsTo, map[string]string{"via": "configMapRef " + dbPoolConfigMap})
		}
		for svc, attrs := range dep.dials {
			b.edge(model.DeploymentID(dep.name), model.K8sServiceID(svc), model.PlatformDials, attrs)
		}
	}
	for _, s := range svcs {
		if len(s.selector) == 0 {
			continue
		}
		for _, dep := range deps {
			if labelsMatch(s.selector, dep.labels) {
				b.edge(model.K8sServiceID(s.name), model.DeploymentID(dep.name), model.PlatformSelects, nil)
			}
		}
	}

	// Every role must run somewhere in the base: a role with no Deployment is
	// a binary nothing deploys.
	for _, r := range node.Roles() {
		found := false
		for _, dep := range deps {
			found = found || dep.nodeType == string(r.Type)
		}
		if !found {
			return fmt.Errorf("role %s has no Deployment in %s or %s", r.Type, deployBase, deployEngineBFF)
		}
	}
	return nil
}

// engineSubcommand reports the subcommand of the engine binary a container
// runs when its command is `<path>/memql <subcommand> ...`, which is how a
// Deployment states that it runs a subcommand rather than the node role the
// image's entrypoint would start. A container with no command, or a command
// that is some other program, runs no engine subcommand. A Deployment that
// runs one and also sets MEMQL_NODE_TYPE is refused (deployPass): the command
// wins, so the role it names would be recorded as running where it does not.
func engineSubcommand(command []string) (string, bool) {
	if len(command) < 2 || filepath.Base(command[0]) != "memql" || command[1] == "" || strings.HasPrefix(command[1], "-") {
		return "", false
	}
	return command[1], true
}

func labelsMatch(selector, labels map[string]string) bool {
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}
