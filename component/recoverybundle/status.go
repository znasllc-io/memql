package recoverybundle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/znasllc-io/memql/component/deploycontrol"
)

// The status record (design record section 9, "Knowing it ran"): ConfigMap
// memql-recovery-bundle-status in the job's own namespace, which every night
// writes last, whatever its outcome, and which an installation's health check
// reads to tell the owner when a bundle is missed (production's database-health
// report keys on lastSuccessAt, keyFingerprint against expectedKeyFingerprint,
// and offsiteLastCopiedAt).
//
// The job creates it on its first night. It is in no repository and carries no
// GitOps tracking label (app.kubernetes.io/instance), so no sync resets or
// prunes it; a record somebody labelled for tracking loses that label on the
// next write.
//
// It holds no Secret value. The rule for Secret NAMES: the record may name a
// Secret the installation's own configuration names (the --master-key
// reference, the --offsite-secret Secret, the ObjectStore's connection-string
// Secret), because those names already sit in the CronJob's and the
// ObjectStore's manifests; a failed night's issue is its error, and the error
// for a missing prerequisite says which of them is missing. It never names a
// Secret a list discovered, except the place where the master key was found
// and cannot be withheld, which the design record (section 2) has the record
// name so the owner knows what to fix; a name that itself holds key material
// is redacted there (masterkey.go). One limit of that rule: WithholdMasterKey's
// refusal of two Secrets with one name, or of an empty name or key, names that
// Secret too; a real API server lists neither.
//
// offsiteLastError may carry an excerpt of the off-site provider's answer, at
// most 512 bytes with the key id, the secret and anything shaped like a
// signature taken out (offsite.go): that is the S3 provider's answer to the
// job's own request, and it holds the error code needed to diagnose a refusal.
// It never carries a Kubernetes API answer's body; nothing in this record does.

// StatusConfigMap is the status record's name, in the job's own namespace.
const StatusConfigMap = "memql-recovery-bundle-status"

// statusLabels are the record's own labels: the component's name and part-of,
// and deliberately no app.kubernetes.io/instance (trackingLabel).
var statusLabels = map[string]string{
	"app.kubernetes.io/name":    "memql-recovery-bundle",
	"app.kubernetes.io/part-of": "memql",
}

// trackingLabel is the label ArgoCD tracks an object by. The record must not
// carry it: a sync would then own, reset and prune a record no repository holds.
const trackingLabel = "app.kubernetes.io/instance"

// The data keys: exactly the design record's section 9 names.
const (
	statusLastAttemptAt          = "lastAttemptAt"
	statusLastSuccessAt          = "lastSuccessAt"
	statusLastBundle             = "lastBundle"
	statusLastBundleSha256       = "lastBundleSha256"
	statusLastBundleBytes        = "lastBundleBytes"
	statusKeyFingerprint         = "keyFingerprint"
	statusExpectedKeyFingerprint = "expectedKeyFingerprint"
	statusPairedBackup           = "pairedBackup"
	statusSecretsIncluded        = "secretsIncluded"
	statusSecretsLeftOut         = "secretsLeftOut"
	statusIssues                 = "issues"
	statusOffsiteLastCopiedAt    = "offsiteLastCopiedAt"
	statusOffsiteLastObject      = "offsiteLastObject"
	statusOffsiteLastError       = "offsiteLastError"
)

const (
	// maxStatusIssues and maxStatusText bound what one night can put in the
	// record (a ConfigMap holds at most 1 MiB): a night has a handful of
	// issues, and an error's text is a few hundred bytes.
	maxStatusIssues = 32
	maxStatusText   = 1024
)

// Status is the record. Which night set a field, as RunSeal writes it:
//
//   - LastAttemptAt and Issues: every night, for that night (Issues includes
//     the night's failure, when it failed, and bad-flag:<flag> for a night its
//     options stopped, RecordRefusedFlag).
//   - ExpectedKeyFingerprint: every night that began, from its option; a night
//     its options stopped leaves it, since that option may be the one at fault.
//   - LastSuccessAt, LastBundle, LastBundleSha256 (bare lower-case hex, what
//     sha256sum prints), LastBundleBytes, PairedBackup (the Backup object's
//     name, empty when the bundle paired with none), SecretsIncluded and
//     SecretsLeftOut: the last night that sealed and proved a bundle, so they
//     describe one bundle together and a failed night leaves them as they were.
//   - KeyFingerprint: the cluster's master key as last read.
//   - OffsiteLastCopiedAt and OffsiteLastObject: the last successful off-site
//     copy. OffsiteLastError: why the last off-site attempt failed, empty when
//     it succeeded.
//
// In the ConfigMap every field is present: times in RFC 3339 (UTC, to the
// second, empty when unset), numbers in decimal, issues comma-separated on one
// line (empty when none).
type Status struct {
	LastAttemptAt, LastSuccessAt                         *time.Time
	LastBundle, LastBundleSha256                         string
	LastBundleBytes                                      int64
	KeyFingerprint, ExpectedKeyFingerprint, PairedBackup string
	SecretsIncluded, SecretsLeftOut                      int
	Issues                                               []string
	OffsiteLastCopiedAt                                  *time.Time
	OffsiteLastObject, OffsiteLastError                  string
}

func statusPath(namespace string) string {
	return "/api/v1/namespaces/" + namespace + "/configmaps/" + StatusConfigMap
}

// ReadStatus reads the record. An absent record is (Status{}, false, nil): the
// first night, or a cluster where the job never ran. A field that does not
// parse (a record edited by hand) reads as unset rather than failing the read,
// so a bad edit cannot keep every later night from writing its record. Errors
// carry no answer body (kube.go).
func ReadStatus(ctx context.Context, api API, namespace string) (Status, bool, error) {
	if !validNamespace(namespace) {
		return Status{}, false, errors.New("the status record's namespace is not a namespace name")
	}
	obj, err := getObject(ctx, api, statusPath(namespace))
	if deploycontrol.IsNotFound(err) {
		return Status{}, false, nil
	}
	if err != nil {
		return Status{}, false, fmt.Errorf("reading the status record %s/%s: %w", namespace, StatusConfigMap, err)
	}
	return statusFromData(mapOf(obj["data"])), true, nil
}

// WriteStatus records s: a GET, then a PUT of the object it read (its
// resourceVersion included, so a write that crossed another fails with a 409
// deploycontrol.IsConflict recognises rather than overwriting it), or a POST
// when there is none. The data is replaced whole, so it holds exactly the
// design record's keys; the object's labels keep what others added, gain the
// record's own and lose the tracking label. Errors carry no answer body.
func WriteStatus(ctx context.Context, api API, namespace string, s Status) error {
	return updateStatus(ctx, api, namespace, func(Status, bool) Status { return s })
}

// updateStatus is a read-modify-write of the record within ONE read: the GET
// that change merges into is the GET whose resourceVersion the PUT carries, so
// a 409 can only mean another writer wrote after it (a POST's 409 means one
// created the record after the GET found none), and nothing that writer wrote
// is overwritten unread. change gets the record as it stands (the zero Status
// and false when there is none). A record that cannot be read is not written.
func updateStatus(ctx context.Context, api API, namespace string, change func(prev Status, found bool) Status) error {
	if !validNamespace(namespace) {
		return errors.New("the status record's namespace is not a namespace name")
	}
	obj, err := getObject(ctx, api, statusPath(namespace))
	switch {
	case deploycontrol.IsNotFound(err):
		labels := map[string]any{}
		for k, v := range statusLabels {
			labels[k] = v
		}
		obj = map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata":   map[string]any{"name": StatusConfigMap, "namespace": namespace, "labels": labels},
			"data":       change(Status{}, false).data(),
		}
		return sendStatus(ctx, api, http.MethodPost, "/api/v1/namespaces/"+namespace+"/configmaps", obj)
	case err != nil:
		return fmt.Errorf("reading the status record %s/%s before writing it: %w", namespace, StatusConfigMap, err)
	}
	s := change(statusFromData(mapOf(obj["data"])), true)
	meta := mapOf(obj["metadata"])
	if meta == nil {
		return fmt.Errorf("the status record %s/%s has no metadata", namespace, StatusConfigMap)
	}
	labels := mapOf(meta["labels"])
	if labels == nil {
		labels = map[string]any{}
	}
	delete(labels, trackingLabel)
	for k, v := range statusLabels {
		labels[k] = v
	}
	meta["labels"] = labels
	delete(obj, "binaryData")
	obj["data"] = s.data()
	return sendStatus(ctx, api, http.MethodPut, statusPath(namespace), obj)
}

func sendStatus(ctx context.Context, api API, method, path string, obj map[string]any) error {
	body, err := json.Marshal(obj)
	if err != nil {
		return errors.New("the status record has no JSON form")
	}
	if _, err := api.Do(ctx, method, path, "application/json", body); err != nil {
		return fmt.Errorf("writing the status record: %w", withoutBody(err))
	}
	return nil
}

// data is the record's ConfigMap data: every key, always.
func (s Status) data() map[string]any {
	return map[string]any{
		statusLastAttemptAt:          formatStatusTime(s.LastAttemptAt),
		statusLastSuccessAt:          formatStatusTime(s.LastSuccessAt),
		statusLastBundle:             oneLine(s.LastBundle),
		statusLastBundleSha256:       oneLine(s.LastBundleSha256),
		statusLastBundleBytes:        strconv.FormatInt(s.LastBundleBytes, 10),
		statusKeyFingerprint:         oneLine(s.KeyFingerprint),
		statusExpectedKeyFingerprint: oneLine(s.ExpectedKeyFingerprint),
		statusPairedBackup:           oneLine(s.PairedBackup),
		statusSecretsIncluded:        strconv.Itoa(s.SecretsIncluded),
		statusSecretsLeftOut:         strconv.Itoa(s.SecretsLeftOut),
		statusIssues:                 strings.Join(statusIssueList(s.Issues), ","),
		statusOffsiteLastCopiedAt:    formatStatusTime(s.OffsiteLastCopiedAt),
		statusOffsiteLastObject:      oneLine(s.OffsiteLastObject),
		statusOffsiteLastError:       oneLine(s.OffsiteLastError),
	}
}

func statusFromData(data map[string]any) Status {
	get := func(k string) string { return str(data[k]) }
	whole := func(k string) int64 {
		n, err := strconv.ParseInt(strings.TrimSpace(get(k)), 10, 64)
		if err != nil {
			return 0
		}
		return n
	}
	count := func(k string) int {
		n, err := strconv.Atoi(strings.TrimSpace(get(k)))
		if err != nil {
			return 0
		}
		return n
	}
	var issues []string
	for _, i := range strings.Split(get(statusIssues), ",") {
		if i = strings.TrimSpace(i); i != "" {
			issues = append(issues, i)
		}
	}
	return Status{
		LastAttemptAt:          parseStatusTime(get(statusLastAttemptAt)),
		LastSuccessAt:          parseStatusTime(get(statusLastSuccessAt)),
		LastBundle:             get(statusLastBundle),
		LastBundleSha256:       get(statusLastBundleSha256),
		LastBundleBytes:        whole(statusLastBundleBytes),
		KeyFingerprint:         get(statusKeyFingerprint),
		ExpectedKeyFingerprint: get(statusExpectedKeyFingerprint),
		PairedBackup:           get(statusPairedBackup),
		SecretsIncluded:        count(statusSecretsIncluded),
		SecretsLeftOut:         count(statusSecretsLeftOut),
		Issues:                 issues,
		OffsiteLastCopiedAt:    parseStatusTime(get(statusOffsiteLastCopiedAt)),
		OffsiteLastObject:      get(statusOffsiteLastObject),
		OffsiteLastError:       get(statusOffsiteLastError),
	}
}

func formatStatusTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func parseStatusTime(s string) *time.Time {
	if s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil
	}
	return &t
}

// statusIssueList is issues as the record holds them: each on one line with
// its commas written as semicolons (the list is comma-separated), blank ones
// dropped, at most maxStatusIssues.
func statusIssueList(issues []string) []string {
	out := make([]string, 0, len(issues))
	for _, i := range issues {
		if i = strings.ReplaceAll(oneLine(i), ",", ";"); i != "" {
			out = append(out, i)
		}
	}
	if len(out) > maxStatusIssues {
		out = out[:maxStatusIssues]
	}
	return out
}

// oneLine is s on one line (line breaks and tabs become spaces, runs of
// them one), trimmed, and at most maxStatusText bytes, cut on a rune boundary.
// Issues and errors go into a record a health check prints line by line.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxStatusText {
		// Back up to the start of the rune the limit falls in. Only the cut is
		// looked at: text that is not UTF-8 elsewhere is JSON's to replace.
		cut := maxStatusText
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	return s
}
