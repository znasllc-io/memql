package recoverybundlecomponent

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The recovery bundle's CronJob and grants (design record
// docs/superpowers/specs/2026-11-25-recovery-bundle-design.md, section 8),
// rendered the way every target composes them. The README beside this file
// lists the same grants with the reason for each; these tests hold the two
// together.

// rule is one RBAC rule as rendered.
type rule struct {
	APIGroups       []string `yaml:"apiGroups"`
	Resources       []string `yaml:"resources"`
	ResourceNames   []string `yaml:"resourceNames"`
	NonResourceURLs []string `yaml:"nonResourceURLs"`
	Verbs           []string `yaml:"verbs"`
}

// renderedObject is the part of a rendered manifest these gates read.
type renderedObject struct {
	Kind     string
	Metadata struct {
		Name        string
		Namespace   string
		Labels      map[string]string
		Annotations map[string]string
	}
	Spec                         map[string]any
	Rules                        []rule
	Subjects                     []struct{ Kind, Name, Namespace string }
	RoleRef                      struct{ Kind, Name string } `yaml:"roleRef"`
	AutomountServiceAccountToken *bool                       `yaml:"automountServiceAccountToken"`
}

// renderTarget renders the component over one overlay the way that target
// gets it. The local overlay composes it itself and is rendered as it ships.
// The cloud overlays do not: they deploy under the shared AppProject, which
// admits no ClusterRole or ClusterRoleBinding (deploy/k8s/overlays,
// TestTheSharedAppProjectAllowsEveryClusterScopedKindTheCloudOverlaysRender),
// so an installation composes the component in its own layer above the
// overlay, under its own project, with its namespace transformer. extra is
// appended to that layer, files are written beside it, and resources are
// added to its resources.
func renderTarget(t *testing.T, target, extra string, files map[string]string, resources ...string) []renderedObject {
	t.Helper()
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		t.Fatal(err)
	}
	relative := func(path string) string {
		p, err := filepath.Rel(dir, path)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.ToSlash(p)
	}
	overlay := filepath.Join(here, "../../overlays", target)
	source := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- " + relative(overlay) + "\n"
	for _, r := range resources {
		source += "- " + r + "\n"
	}
	if !composesComponent(t, overlay, here) {
		source += "components:\n- " + relative(here) + "\n"
		source += "transformers:\n- " + relative(filepath.Join(overlay, "namespace-transformer.yaml")) + "\n"
	}
	source += extra
	files["kustomization.yaml"] = source
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return renderDir(t, dir)
}

// composesComponent says whether an overlay's own kustomization lists this
// component, read from the file rather than kept in a list beside it.
func composesComponent(t *testing.T, overlay, component string) bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(overlay, "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var k struct {
		Components []string `yaml:"components"`
	}
	if err := yaml.Unmarshal(raw, &k); err != nil {
		t.Fatal(err)
	}
	for _, c := range k.Components {
		if filepath.Clean(filepath.Join(overlay, c)) == filepath.Clean(component) {
			return true
		}
	}
	return false
}

// renderOverlay is renderTarget with nothing added.
func renderOverlay(t *testing.T, target string) []renderedObject {
	t.Helper()
	return renderTarget(t, target, "", map[string]string{})
}

// renderDir renders a kustomization with whichever supported renderer is
// installed.
func renderDir(t *testing.T, dir string) []renderedObject {
	t.Helper()
	renderer, args := "kubectl", []string{"kustomize", "--load-restrictor", "LoadRestrictionsNone"}
	if _, err := exec.LookPath(renderer); err != nil {
		renderer, args = "kustomize", []string{"build", "--load-restrictor", "LoadRestrictionsNone"}
		if _, err = exec.LookPath(renderer); err != nil {
			t.Skip("neither supported renderer is installed")
		}
	}
	out, err := exec.Command(renderer, append(args, dir)...).CombinedOutput()
	if err != nil {
		t.Fatalf("render %s: %v\n%s", dir, err, out)
	}
	decoder := yaml.NewDecoder(strings.NewReader(string(out)))
	var objects []renderedObject
	for {
		var o renderedObject
		err = decoder.Decode(&o)
		if err == io.EOF {
			return objects
		}
		if err != nil {
			t.Fatal(err)
		}
		objects = append(objects, o)
	}
}

// job is the part of the CronJob these gates read.
type job struct {
	Schedule                   string
	TimeZone                   string `yaml:"timeZone"`
	ConcurrencyPolicy          string `yaml:"concurrencyPolicy"`
	StartingDeadlineSeconds    int    `yaml:"startingDeadlineSeconds"`
	SuccessfulJobsHistoryLimit int    `yaml:"successfulJobsHistoryLimit"`
	FailedJobsHistoryLimit     int    `yaml:"failedJobsHistoryLimit"`
	Suspend                    bool
	JobTemplate                struct {
		Spec struct {
			ActiveDeadlineSeconds   int `yaml:"activeDeadlineSeconds"`
			BackoffLimit            int `yaml:"backoffLimit"`
			TTLSecondsAfterFinished int `yaml:"ttlSecondsAfterFinished"`
			Template                struct {
				Metadata struct{ Labels map[string]string }
				Spec     struct {
					ServiceAccountName           string            `yaml:"serviceAccountName"`
					AutomountServiceAccountToken *bool             `yaml:"automountServiceAccountToken"`
					RestartPolicy                string            `yaml:"restartPolicy"`
					NodeSelector                 map[string]string `yaml:"nodeSelector"`
					Tolerations                  []any
					Volumes                      []any
					SecurityContext              struct {
						RunAsNonRoot   bool `yaml:"runAsNonRoot"`
						RunAsUser      int  `yaml:"runAsUser"`
						RunAsGroup     int  `yaml:"runAsGroup"`
						SeccompProfile struct {
							Type string
						} `yaml:"seccompProfile"`
					} `yaml:"securityContext"`
					Containers []struct {
						Name            string
						Image           string
						ImagePullPolicy string `yaml:"imagePullPolicy"`
						Command         []string
						Args            []string
						Env             []struct {
							Name      string
							Value     string
							ValueFrom struct {
								FieldRef struct {
									FieldPath string `yaml:"fieldPath"`
								} `yaml:"fieldRef"`
							} `yaml:"valueFrom"`
						}
						EnvFrom      []any `yaml:"envFrom"`
						VolumeMounts []any `yaml:"volumeMounts"`
						Resources    struct {
							Requests map[string]string
							Limits   map[string]string
						}
						SecurityContext struct {
							ReadOnlyRootFilesystem   bool  `yaml:"readOnlyRootFilesystem"`
							AllowPrivilegeEscalation *bool `yaml:"allowPrivilegeEscalation"`
							Capabilities             struct {
								Drop []string
								Add  []string
							}
						} `yaml:"securityContext"`
					}
				}
			}
		}
	} `yaml:"jobTemplate"`
}

const name = "memql-recovery-bundle"

func cronJobOf(t *testing.T, objects []renderedObject) job {
	t.Helper()
	var found []renderedObject
	for _, o := range objects {
		if o.Kind == "CronJob" && o.Metadata.Name == name {
			found = append(found, o)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d %s CronJobs rendered, want exactly 1", len(found), name)
	}
	if found[0].Metadata.Namespace != "memql" {
		t.Fatalf("the CronJob rendered in namespace %q, want the installation's, memql", found[0].Metadata.Namespace)
	}
	raw, err := yaml.Marshal(found[0].Spec)
	if err != nil {
		t.Fatal(err)
	}
	var j job
	if err := yaml.Unmarshal(raw, &j); err != nil {
		t.Fatal(err)
	}
	if n := len(j.JobTemplate.Spec.Template.Spec.Containers); n != 1 {
		t.Fatalf("%d containers, want 1", n)
	}
	return j
}

// targets are the overlays the component is rendered over: local composes it,
// and an installation on either cloud overlay composes it above that overlay.
var targets = []string{"local", "cloud", "cloud-entry"}

// Only the local overlay composes the component itself, and it does.
func TestOnlyTheLocalOverlayComposesTheComponent(t *testing.T) {
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range targets {
		if got, want := composesComponent(t, filepath.Join(here, "../../overlays", target), here), target == "local"; got != want {
			t.Errorf("overlay %s composes the component: %v, want %v", target, got, want)
		}
	}
}

// The CronJob renders once on every target with the same shape: what a target
// varies is the overlay above it.
func TestRecoveryBundleRendersInEveryOverlay(t *testing.T) {
	for _, target := range targets {
		t.Run(target, func(t *testing.T) {
			j := cronJobOf(t, renderOverlay(t, target))
			if j.Suspend {
				t.Error("the job ships suspended: a night nobody notices is skipped is the failure it exists to prevent")
			}
			if j.ConcurrencyPolicy != "Forbid" || j.StartingDeadlineSeconds != 600 ||
				j.SuccessfulJobsHistoryLimit != 2 || j.FailedJobsHistoryLimit != 3 {
				t.Errorf("concurrency %q, starting deadline %d, history %d/%d", j.ConcurrencyPolicy, j.StartingDeadlineSeconds,
					j.SuccessfulJobsHistoryLimit, j.FailedJobsHistoryLimit)
			}
			spec := j.JobTemplate.Spec
			// The subcommand ends itself at --wait (2h) plus 20 minutes, and then
			// writes its status: the deadline must leave room for both.
			if spec.BackoffLimit != 0 || spec.ActiveDeadlineSeconds != 9000 || spec.TTLSecondsAfterFinished != 86400 {
				t.Errorf("backoff %d, deadline %d, ttl %d", spec.BackoffLimit, spec.ActiveDeadlineSeconds, spec.TTLSecondsAfterFinished)
			}
			if spec.ActiveDeadlineSeconds < 2*3600+20*60+60 {
				t.Errorf("activeDeadlineSeconds %d leaves the subcommand no time to record the night", spec.ActiveDeadlineSeconds)
			}
			pod := spec.Template.Spec
			if pod.ServiceAccountName != name || pod.AutomountServiceAccountToken == nil || !*pod.AutomountServiceAccountToken {
				t.Errorf("service account %q, automount %v: the pod needs the token its ServiceAccount does not mount by default", pod.ServiceAccountName, pod.AutomountServiceAccountToken)
			}
			if pod.RestartPolicy != "Never" {
				t.Errorf("restartPolicy %q", pod.RestartPolicy)
			}
			if want := map[string]string{"app.kubernetes.io/name": name}; !reflect.DeepEqual(spec.Template.Metadata.Labels, want) {
				t.Errorf("pod labels %v, want %v alone (part-of=memql would put it under the node PodMonitor)", spec.Template.Metadata.Labels, want)
			}
			if len(pod.NodeSelector) != 0 || len(pod.Tolerations) != 0 {
				t.Errorf("selector %v, tolerations %v: a pool name is one installation's value", pod.NodeSelector, pod.Tolerations)
			}
			if len(pod.Volumes) != 0 {
				t.Errorf("volumes %v: every value stays in memory, and the token is the projected one", pod.Volumes)
			}
			sc := pod.SecurityContext
			if !sc.RunAsNonRoot || sc.RunAsUser != 65532 || sc.RunAsGroup != 65532 || sc.SeccompProfile.Type != "RuntimeDefault" {
				t.Errorf("pod security context %+v", sc)
			}
			c := pod.Containers[0]
			if !reflect.DeepEqual(c.Command, []string{"/app/memql", "recovery-bundle", "seal"}) {
				t.Errorf("command %v", c.Command)
			}
			if !reflect.DeepEqual(c.Args, []string{"--cluster=memql-db", "--container=memql-recovery-bundles"}) {
				t.Errorf("args %v", c.Args)
			}
			env := map[string]string{}
			for _, e := range c.Env {
				env[e.Name] = e.Value
				if e.Name == "POD_NAMESPACE" {
					env[e.Name] = "fieldRef:" + e.ValueFrom.FieldRef.FieldPath
				}
			}
			if want := map[string]string{"POD_NAMESPACE": "fieldRef:metadata.namespace", "GOMEMLIMIT": "400MiB"}; !reflect.DeepEqual(env, want) {
				t.Errorf("env %v, want %v", env, want)
			}
			if len(c.EnvFrom) != 0 || len(c.VolumeMounts) != 0 {
				t.Errorf("envFrom %v, mounts %v: the job reads what it needs through the API, so nothing in the pod spec carries or shows a value", c.EnvFrom, c.VolumeMounts)
			}
			if want := map[string]string{"cpu": "20m", "memory": "64Mi"}; !reflect.DeepEqual(c.Resources.Requests, want) {
				t.Errorf("requests %v, want %v", c.Resources.Requests, want)
			}
			if want := map[string]string{"cpu": "500m", "memory": "512Mi"}; !reflect.DeepEqual(c.Resources.Limits, want) {
				t.Errorf("limits %v, want %v", c.Resources.Limits, want)
			}
			csc := c.SecurityContext
			if !csc.ReadOnlyRootFilesystem || csc.AllowPrivilegeEscalation == nil || *csc.AllowPrivilegeEscalation ||
				!reflect.DeepEqual(csc.Capabilities.Drop, []string{"ALL"}) || len(csc.Capabilities.Add) != 0 {
				t.Errorf("container security context %+v", csc)
			}
			if target == "local" && c.ImagePullPolicy != "IfNotPresent" {
				t.Errorf("imagePullPolicy %q: the local image is imported into k3d and is in no registry", c.ImagePullPolicy)
			}
		})
	}
}

func TestRecoveryBundleScheduleIsFiveFieldUTC(t *testing.T) {
	for _, target := range targets {
		t.Run(target, func(t *testing.T) {
			j := cronJobOf(t, renderOverlay(t, target))
			// Five fields: a Kubernetes CronJob's grammar, not the ScheduledBackup's
			// six (seconds first). Ten past the 03:00 backup, in UTC whatever the
			// controller manager's own zone is.
			if j.Schedule != "10 3 * * *" || len(strings.Fields(j.Schedule)) != 5 || j.TimeZone != "Etc/UTC" {
				t.Errorf("schedule %q, time zone %q", j.Schedule, j.TimeZone)
			}
		})
	}
}

// The CronJob runs the engine image the installation pins for the bff, from
// the same images: entry, so a release moves both and no second image is
// pinned, qualified or scanned. The local overlay composes the component in
// the layer of its images: block, so the two match as it ships. Above a cloud
// overlay that overlay's images: block has already run, so the entry that pins
// both is the installation's own, in the layer that composes the component
// (README.md, "What it ships"); without one the job would ask for the
// placeholder tag.
func TestRecoveryBundleImageFollowsTheBffImage(t *testing.T) {
	objects := renderOverlay(t, "local")
	if got, want := cronJobOf(t, objects).JobTemplate.Spec.Template.Spec.Containers[0].Image, renderedBffImage(t, objects); got != want || !strings.HasSuffix(want, ":local") {
		t.Errorf("local: image %q, want the bff's locally built %q", got, want)
	}
	const digest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	extra := fmt.Sprintf("images:\n- name: acrmemql.azurecr.io/memql-bff\n  digest: %s\n", digest)
	for _, target := range []string{"cloud", "cloud-entry"} {
		t.Run(target, func(t *testing.T) {
			objects := renderTarget(t, target, extra, map[string]string{})
			got := cronJobOf(t, objects).JobTemplate.Spec.Template.Spec.Containers[0].Image
			if want := "acrmemql.azurecr.io/memql-bff@" + digest; got != want || got != renderedBffImage(t, objects) {
				t.Errorf("an installation's bff pin gives the job %q and the bff %q, want both %q", got, renderedBffImage(t, objects), want)
			}
		})
	}
}

func renderedBffImage(t *testing.T, objects []renderedObject) string {
	t.Helper()
	for _, o := range objects {
		if o.Kind != "Deployment" || o.Metadata.Name != "bff" {
			continue
		}
		raw, err := yaml.Marshal(o.Spec)
		if err != nil {
			t.Fatal(err)
		}
		var spec struct {
			Template struct {
				Spec struct {
					Containers []struct{ Name, Image string }
				}
			}
		}
		if err := yaml.Unmarshal(raw, &spec); err != nil {
			t.Fatal(err)
		}
		for _, c := range spec.Template.Spec.Containers {
			if strings.Contains(c.Image, "memql-bff") {
				return c.Image
			}
		}
	}
	t.Fatal("no bff Deployment with a memql-bff container rendered")
	return ""
}

// wantRule is a rule as the README lists it.
type wantRule struct {
	group, resource, names, verbs string
}

func (w wantRule) key() string { return w.group + "|" + w.resource + "|" + w.names + "|" + w.verbs }

func ruleKeys(rules []rule) []string {
	var out []string
	for _, r := range rules {
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				verbs := slices.Clone(r.Verbs)
				slices.Sort(verbs)
				out = append(out, wantRule{g, res, strings.Join(r.ResourceNames, ","), strings.Join(verbs, ",")}.key())
			}
		}
		for _, u := range r.NonResourceURLs {
			verbs := slices.Clone(r.Verbs)
			slices.Sort(verbs)
			out = append(out, wantRule{"", "url:" + u, "", strings.Join(verbs, ",")}.key())
		}
	}
	slices.Sort(out)
	return out
}

// The grants are exactly those of the design record's section 8, as the README
// lists them: reads of what the bundle captures, one ConfigMap it may write,
// and nothing that writes a Secret, changes an object it reads or deletes
// anything. No wildcard anywhere, and no Secret at cluster scope.
func TestRecoveryBundleGrantsAreExactlyTheDocumentedOnes(t *testing.T) {
	read := []wantRule{
		{"", "secrets", "", "get,list"},
		{"", "serviceaccounts", "", "get,list"},
		{"", "namespaces", "", "get"},
		{"", "configmaps", "memql-domain", "get"},
		{"external-secrets.io", "secretstores", "", "get,list"},
		{"external-secrets.io", "externalsecrets", "", "get,list"},
		{"postgresql.cnpg.io", "clusters", "", "get,list"},
		{"postgresql.cnpg.io", "databases", "", "get,list"},
		{"postgresql.cnpg.io", "scheduledbackups", "", "get,list"},
		{"postgresql.cnpg.io", "poolers", "", "get,list"},
		{"postgresql.cnpg.io", "backups", "", "get,list"},
		{"barmancloud.cnpg.io", "objectstores", "", "get,list"},
		{"argoproj.io", "applications", "", "get,list"},
		{"argoproj.io", "appprojects", "", "get,list"},
		{"argoproj.io", "applicationsets", "", "get,list"},
		{"cert-manager.io", "certificates", "", "get,list"},
		{"cert-manager.io", "issuers", "", "get,list"},
		{"networking.k8s.io", "ingresses", "", "get,list"},
	}
	inventory := []wantRule{
		{"", "nodes", "", "list"},
		{"apps", "deployments", "", "list"},
		{"apps", "statefulsets", "", "list"},
		{"apps", "daemonsets", "", "list"},
		{"batch", "cronjobs", "", "list"},
		{"cert-manager.io", "clusterissuers", "", "list"},
		{"external-secrets.io", "clustersecretstores", "", "list"},
		{"", "url:/version", "", "get"},
	}
	status := []wantRule{
		{"", "configmaps", "", "create"},
		{"", "configmaps", "memql-recovery-bundle-status", "get,update"},
	}
	keys := func(ws []wantRule) []string {
		var out []string
		for _, w := range ws {
			out = append(out, w.key())
		}
		slices.Sort(out)
		return out
	}

	for _, target := range targets {
		t.Run(target, func(t *testing.T) {
			seen := map[string]bool{}
			for _, o := range renderOverlay(t, target) {
				id := o.Kind + "/" + o.Metadata.Name
				if !strings.HasPrefix(o.Metadata.Name, name) {
					continue
				}
				for _, r := range o.Rules {
					for _, field := range [][]string{r.APIGroups, r.Resources, r.ResourceNames, r.NonResourceURLs, r.Verbs} {
						if slices.Contains(field, "*") {
							t.Errorf("%s: a wildcard in %+v", id, r)
						}
					}
					for _, v := range r.Verbs {
						if !slices.Contains([]string{"get", "list", "create", "update"}, v) {
							t.Errorf("%s: verb %q; the job reads, and writes one ConfigMap", id, v)
						}
						if (v == "create" || v == "update") && !reflect.DeepEqual(r.Resources, []string{"configmaps"}) {
							t.Errorf("%s: %s on %v; the job writes nothing but its status ConfigMap", id, v, r.Resources)
						}
					}
				}
				seen[id] = true
				switch id {
				case "ServiceAccount/" + name:
					if o.Metadata.Namespace != "memql" || o.AutomountServiceAccountToken == nil || *o.AutomountServiceAccountToken {
						t.Errorf("%s: namespace %q, automount %v; nothing but the CronJob's pod mounts its token", id, o.Metadata.Namespace, o.AutomountServiceAccountToken)
					}
				case "ClusterRole/memql-recovery-bundle-read":
					if got, want := ruleKeys(o.Rules), keys(read); !reflect.DeepEqual(got, want) {
						t.Errorf("%s rules\n got %v\nwant %v", id, got, want)
					}
				case "ClusterRole/memql-recovery-bundle-inventory":
					if got, want := ruleKeys(o.Rules), keys(inventory); !reflect.DeepEqual(got, want) {
						t.Errorf("%s rules\n got %v\nwant %v", id, got, want)
					}
					for _, r := range o.Rules {
						if slices.Contains(r.Resources, "secrets") {
							t.Errorf("%s: Secrets at cluster scope", id)
						}
					}
				case "Role/memql-recovery-bundle-status":
					if got, want := ruleKeys(o.Rules), keys(status); o.Metadata.Namespace != "memql" || !reflect.DeepEqual(got, want) {
						t.Errorf("%s in %q rules\n got %v\nwant %v", id, o.Metadata.Namespace, got, want)
					}
				case "RoleBinding/memql-recovery-bundle-read":
					requireBinding(t, o, "memql", "ClusterRole", "memql-recovery-bundle-read")
				case "ClusterRoleBinding/memql-recovery-bundle-inventory":
					requireBinding(t, o, "", "ClusterRole", "memql-recovery-bundle-inventory")
				case "RoleBinding/memql-recovery-bundle-status":
					requireBinding(t, o, "memql", "Role", "memql-recovery-bundle-status")
				case "CronJob/" + name:
				default:
					t.Errorf("%s is not one the README lists", id)
				}
			}
			for _, id := range []string{"ServiceAccount/" + name, "ClusterRole/memql-recovery-bundle-read", "RoleBinding/memql-recovery-bundle-read",
				"ClusterRole/memql-recovery-bundle-inventory", "ClusterRoleBinding/memql-recovery-bundle-inventory",
				"Role/memql-recovery-bundle-status", "RoleBinding/memql-recovery-bundle-status", "CronJob/" + name} {
				if !seen[id] {
					t.Errorf("%s did not render", id)
				}
			}
		})
	}
}

func requireBinding(t *testing.T, o renderedObject, namespace, roleKind, role string) {
	t.Helper()
	if o.Metadata.Namespace != namespace || o.RoleRef.Kind != roleKind || o.RoleRef.Name != role ||
		len(o.Subjects) != 1 || o.Subjects[0].Kind != "ServiceAccount" || o.Subjects[0].Name != name || o.Subjects[0].Namespace != "memql" {
		t.Errorf("%s/%s in %q binds %s/%s to %+v", o.Kind, o.Metadata.Name, o.Metadata.Namespace, o.RoleRef.Kind, o.RoleRef.Name, o.Subjects)
	}
}

// What an installation adds from its own overlay, as the README tells it to:
// a captured namespace (its RoleBinding plus --namespaces), the off-site
// settings, a pool, and the workload identity its storage needs. Written as
// target patches, which match nothing until a release carrying the component is
// pinned, so the same overlay renders before and after. The --namespaces value
// is quoted: in a flow mapping its comma would end the value, and the job
// would capture memql alone.
func TestAnInstallationSetsTheJobFromItsOverlay(t *testing.T) {
	patches := `patches:
- target: {kind: CronJob, name: memql-recovery-bundle}
  patch: |-
    - {op: add, path: /spec/jobTemplate/spec/template/spec/containers/0/args/-, value: "--namespaces=memql,argocd"}
    - {op: add, path: /spec/jobTemplate/spec/template/spec/containers/0/args/-, value: --offsite-secret=memql-recovery-offsite}
    - {op: add, path: /spec/jobTemplate/spec/template/metadata/labels/azure.workload.identity~1use, value: "true"}
    - {op: add, path: /spec/jobTemplate/spec/template/spec/nodeSelector, value: {agentpool: mesh}}
- target: {kind: ServiceAccount, name: memql-recovery-bundle}
  patch: |-
    - {op: add, path: /metadata/annotations, value: {azure.workload.identity/client-id: 00000000-0000-0000-0000-000000000000}}
`
	binding := `apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: memql-recovery-bundle-read
  namespace: argocd
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: memql-recovery-bundle-read
subjects:
  - kind: ServiceAccount
    name: memql-recovery-bundle
    namespace: memql
`
	objects := renderTarget(t, "cloud-entry", patches, map[string]string{"extra-namespace-binding.yaml": binding}, "extra-namespace-binding.yaml")
	j := cronJobOf(t, objects)
	pod := j.JobTemplate.Spec.Template
	if want := []string{"--cluster=memql-db", "--container=memql-recovery-bundles", "--namespaces=memql,argocd", "--offsite-secret=memql-recovery-offsite"}; !reflect.DeepEqual(pod.Spec.Containers[0].Args, want) {
		t.Errorf("args %v, want %v", pod.Spec.Containers[0].Args, want)
	}
	if pod.Metadata.Labels["azure.workload.identity/use"] != "true" || pod.Spec.NodeSelector["agentpool"] != "mesh" {
		t.Errorf("labels %v, selector %v", pod.Metadata.Labels, pod.Spec.NodeSelector)
	}
	bindings := 0
	for _, o := range objects {
		switch {
		case o.Kind == "ServiceAccount" && o.Metadata.Name == name:
			if o.Metadata.Annotations["azure.workload.identity/client-id"] == "" {
				t.Error("the ServiceAccount annotation did not reach the ServiceAccount")
			}
		case o.Kind == "RoleBinding" && o.Metadata.Name == "memql-recovery-bundle-read":
			bindings++
			requireBinding(t, o, o.Metadata.Namespace, "ClusterRole", "memql-recovery-bundle-read")
		}
	}
	if bindings != 2 {
		t.Errorf("%d read bindings, want one per captured namespace (memql and argocd)", bindings)
	}
}

// MemQL Cloud tenants (several namespaces under one Argo CD) do not compose the
// component: its cluster-scoped grants have fixed names, its inventory reads
// the whole cluster, and nobody has yet decided who holds a tenant's key
// offline (design record, Known limitations). Every committed tenant example
// renders without it, and the template names no recovery-bundle component.
func TestTenantTemplateDoesNotComposeRecoveryBundle(t *testing.T) {
	template, err := os.ReadFile("../tenant/template/kustomization.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(template), "recovery-bundle") {
		t.Fatal("the tenant template composes the recovery bundle")
	}
	examples, err := filepath.Glob("../examples/tenant-*")
	if err != nil || len(examples) == 0 {
		t.Fatalf("no tenant examples to render (%v)", err)
	}
	for _, ex := range examples {
		t.Run(filepath.Base(ex), func(t *testing.T) {
			abs, err := filepath.Abs(ex)
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range renderDir(t, abs) {
				if strings.HasPrefix(o.Metadata.Name, name) {
					t.Errorf("%s/%s rendered in a tenant", o.Kind, o.Metadata.Name)
				}
			}
		})
	}
}
