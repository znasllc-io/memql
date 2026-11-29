package recoverybundle

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
)

// Checking a rebuilt cluster against a bundle (design record section 7,
// "check"): every Secret and key the bundle captured is read from the live
// cluster, hashed, and compared with the digest open wrote into
// manifest.json, by name only. check compares Secrets and nothing else:
// objects cannot match after a real rebuild (the recovery Cluster is generated
// rather than copied, and API defaulting and controllers rewrite Applications,
// ExternalSecrets and Certificates), and open already proves every file it
// writes against the object fingerprints.
//
// It runs in the rebuilt cluster as a one-off Job, under a ServiceAccount
// that may get the Secrets of the captured namespaces and nothing else: in
// cluster only, like the rest of the engine's Kubernetes access, because
// reading a kubeconfig is what client-go is for and the workspace does not
// carry it. One GET per Secret the manifest names, never a list, so the grant
// can be get alone and nothing outside the bundle is read.

// The states of one compared key.
const (
	CheckMatch   = "match"   // the live value is the one the bundle captured
	CheckDiffers = "differs" // the key is there with another value
	CheckMissing = "missing" // the Secret, or this key of it, is not there
	CheckExtra   = "extra"   // the live Secret has a key the bundle does not
)

// CheckResult is one compared key. Key is empty for a Secret the bundle holds
// with no keys at all, so that its absence is reported too. It carries names
// and a state, never a value or a digest: the Job's log is readable by anyone
// with pod-log access in the rebuilt cluster, and a digest of a short value is
// a way to test guesses.
type CheckResult struct {
	Namespace string `json:"namespace"`
	Secret    string `json:"secret"`
	Key       string `json:"key,omitempty"`
	Class     string `json:"class"`
	State     string `json:"state"`
	// Fails says this result is what keeps the check from passing, under the
	// mode it ran in (checkFails).
	Fails bool `json:"fails,omitempty"`
}

// CheckReport is the whole comparison: Pass when no result fails, Failures
// the number that do.
type CheckReport struct {
	Pass     bool          `json:"pass"`
	Failures int           `json:"failures"`
	Results  []CheckResult `json:"results"`
}

// manifestDigest is the shape of every value digest open writes
// (ValueFingerprint): anything else is not a manifest open made.
var manifestDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ReadManifest decodes manifest.json as open writes it and refuses anything
// else with ErrUnsupported: another format, trailing data, and a Secret whose
// namespace, name, class, key or digest is not of the shape a bundle holds. The
// file is not authenticated (it sits beside the opened Secrets, and whoever
// holds it could edit it), and its names become request paths, so a name that
// is not a Kubernetes name would otherwise build a path of its own. The same
// Secret twice is refused too: its second entry would compare against digests
// the first did not hold. Errors name positions, never a value.
func ReadManifest(data []byte) (Manifest, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		// A decoder's error can quote the input.
		return Manifest{}, fmt.Errorf("%w: the manifest is not the JSON document open writes", ErrUnsupported)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Manifest{}, fmt.Errorf("%w: the manifest has data after its JSON document", ErrUnsupported)
	}
	if m.Format != 1 {
		return Manifest{}, fmt.Errorf("%w: manifest format %d (this engine reads format 1)", ErrUnsupported, m.Format)
	}
	seen := map[string]bool{}
	for i, s := range m.Secrets {
		at := fmt.Sprintf("manifest Secret %d of %d", i+1, len(m.Secrets))
		switch {
		case !validNamespace(s.Namespace):
			return Manifest{}, fmt.Errorf("%w: %s has no namespace name", ErrUnsupported, at)
		case !validName(s.Name):
			return Manifest{}, fmt.Errorf("%w: %s has no Secret name", ErrUnsupported, at)
		case s.Class != ClassClusterOnly && s.Class != ClassKeyVault && s.Class != ClassCertificate:
			return Manifest{}, fmt.Errorf("%w: %s has a class a bundle does not assign", ErrUnsupported, at)
		case seen[s.Namespace+"/"+s.Name]:
			return Manifest{}, fmt.Errorf("%w: %s is listed twice", ErrUnsupported, at)
		}
		seen[s.Namespace+"/"+s.Name] = true
		for k, mk := range s.Keys {
			if !validDataKey(k) || !manifestDigest.MatchString(mk.Fingerprint) {
				return Manifest{}, fmt.Errorf("%w: %s has a key or a digest of a shape open never writes", ErrUnsupported, at)
			}
		}
	}
	return m, nil
}

// Check compares the live cluster's Secrets with the manifest's (see the file
// comment). strict picks the mode, as the design record's check table says:
//
//   - default, for a real rebuild: a cluster-only Secret or key that is
//     missing or different fails, because nothing but the bundle holds those
//     values. A certificate that differs or is missing (re-issued, or its
//     Secret not created because creating it is optional) and a key-vault
//     value that differs or is missing (External Secrets recreates them from
//     the vault, which may hold a newer value) are reported and pass.
//   - strict, for a restore test, where every Secret was created from the
//     bundle: any captured Secret or key that is missing or different fails,
//     in every class.
//
// In both, keys the live Secret has and the bundle does not are reported as
// extra and pass: the bundle cannot know what was added after it.
//
// A Secret answering 404 is missing. Any other failure to read one is an
// error and no report: a 403 is a *PrerequisiteError naming the Secret and the
// grant (the check Job lacks it, which says nothing about the rebuild), and a
// 5xx or a dropped connection is the API server's answer, never a result.
// Errors carry no answer body.
func Check(ctx context.Context, api API, m Manifest, strict bool) (CheckReport, error) {
	report := CheckReport{Results: []CheckResult{}}
	for _, s := range m.Secrets {
		results, err := checkSecret(ctx, api, s, strict)
		if err != nil {
			return CheckReport{}, err
		}
		report.Results = append(report.Results, results...)
	}
	slices.SortFunc(report.Results, func(a, b CheckResult) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Secret, b.Secret), cmp.Compare(a.Key, b.Key))
	})
	for _, r := range report.Results {
		if r.Fails {
			report.Failures++
		}
	}
	report.Pass = report.Failures == 0
	return report, nil
}

// checkSecret compares one Secret, reading it once. Each live value is hashed
// and let go; only the comparison's outcome is kept.
func checkSecret(ctx context.Context, api API, s ManifestSecret, strict bool) ([]CheckResult, error) {
	result := func(key, state string) CheckResult {
		return CheckResult{
			Namespace: s.Namespace, Secret: s.Name, Key: key, Class: string(s.Class), State: state,
			Fails: checkFails(s.Class, state, strict),
		}
	}
	name := s.Namespace + "/" + s.Name
	obj, err := getObject(ctx, api, "/api/v1/namespaces/"+s.Namespace+"/secrets/"+s.Name)
	switch {
	case statusCode(err) == http.StatusNotFound:
		if len(s.Keys) == 0 {
			return []CheckResult{result("", CheckMissing)}, nil
		}
		out := make([]CheckResult, 0, len(s.Keys))
		for k := range s.Keys {
			out = append(out, result(k, CheckMissing))
		}
		return out, nil
	case statusCode(err) == http.StatusForbidden:
		return nil, &PrerequisiteError{What: "the Secret " + name +
			" cannot be read (403 Forbidden): the check Job's ServiceAccount needs get on secrets in namespace " + s.Namespace}
	case err != nil:
		return nil, fmt.Errorf("reading the Secret %s: %w", name, err)
	}

	live, ok := obj["data"].(map[string]any)
	if !ok && obj["data"] != nil {
		return nil, fmt.Errorf("reading the Secret %s: its data field is not an object", name)
	}
	if len(s.Keys) == 0 && len(live) == 0 {
		return []CheckResult{result("", CheckMatch)}, nil
	}
	out := make([]CheckResult, 0, len(s.Keys)+len(live))
	for k, mk := range s.Keys {
		enc, present := live[k]
		if !present {
			out = append(out, result(k, CheckMissing))
			continue
		}
		state := CheckDiffers
		if v, err := base64.StdEncoding.DecodeString(str(enc)); err == nil && ValueFingerprint(v) == mk.Fingerprint {
			state = CheckMatch
		}
		out = append(out, result(k, state))
	}
	for k := range live {
		if _, captured := s.Keys[k]; !captured {
			out = append(out, result(k, CheckExtra))
		}
	}
	return out, nil
}

// checkFails says whether one result keeps the check from passing (Check's
// comment gives the rule and its reasons).
func checkFails(class Class, state string, strict bool) bool {
	if state != CheckDiffers && state != CheckMissing {
		return false
	}
	return strict || class == ClassClusterOnly
}
