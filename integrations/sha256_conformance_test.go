package integrations

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/core/repowalk"
)

// TestNoSHA256InIntegrations enforces that no file under integrations/
// imports `crypto/sha256` for the purpose of building a shortId / cache
// key / fingerprint. Every such site goes through core/id helpers
// (id.NewShortId for fresh opaque ids, id.New().MustFromMap for
// deterministic content-addressed ids, id.New().FromString for plain
// content fingerprints).
//
// Surfaced by memql#102 -- the daily-space integration's `daily-`-
// prefixed shortId violated the no-concept-prefix anti-pattern. The
// fix went onto id.MustFromMap; this test pins the rule across the
// rest of integrations/ so the next sha256 import is caught at
// compile-time, not via a runtime cockpit regression.
//
// If a NEW site truly needs raw sha256 (e.g. a wire-format hash
// that has to interoperate with an external system at a specific
// byte width / algorithm), add it to the allow-list below with a
// comment explaining why the core/id helper isn't appropriate.
func TestNoSHA256InIntegrations(t *testing.T) {
	// Resolve the integrations/ root from this test file's location.
	// go test sets the working directory to the package under test,
	// which IS integrations/ -- so "." is the root.
	root, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}

	// Allow-list: filename -> reason. These are protocol or cryptographic
	// operations, never a shortId or cache key, which stay on core/id.
	//
	// (The artifacts-labels feature briefly needed an entry here for a
	// Go-side re-derivation of createArtifact's hash-based id. Review
	// round 1 replaced that with libraryArtifactBySourceConceptRef -- a
	// DSL query filtering on the declared sourceConceptRef payload field
	// -- specifically to remove the unguarded coupling a duplicated hash
	// expression created, so the entry is gone rather than kept.)
	allow := map[string]string{
		"calls/media_signal.go":                  "derives the fixed native-to-Caddy guard credential with the exact SHA-256 byte algorithm also used by local/cloud OpenSSL helpers; core/id would break that authenticated protocol",
		"calls/media_signal_auth.go":             "signs and verifies the native media admission proof with HMAC-SHA256; core/id is not a keyed cryptographic authentication primitive",
		"calls/media_permissions_live_test.go":   "independently derives the fixed native-to-Caddy SHA-256 guard credential for real-provider permission and reconnect tests",
		"calls/still_capture_proof_live_test.go": "independently derives the fixed native-to-Caddy SHA-256 guard credential for the opt-in local still-capture proof, as the permissions test above does; a design-record proof, not a shipped path",
		"calls/media_capacity_live_db_test.go":   "records standard SHA-256 checksums of exact source and prior receipt bytes for independently verifiable capacity evidence; these are byte-integrity receipts, not identifiers",
		"calls/providers/webhooks.go":            "Stripe and Didit require HMAC-SHA256 webhook signatures over exact wire bytes; core/id is not the provider signature algorithm",
		"calls/providers/providers_test.go":      "independently constructs provider HMAC-SHA256 webhook fixtures to test signature, replay and payload verification",
		"calls/commerce_webhook_test.go":         "constructs Stripe/Didit protocol signatures for native commerce webhook integration tests",
		"calls/account_authenticator_test.go":    "software authenticator emits the WebAuthn protocol's exact SHA-256 RP ID, client data and ES256 signature digests; these are wire bytes, not row identities",
		"release/installation_overlay.go":        "BeforeSHA256 is the bounded GitHub branch writer's exact standard SHA-256 checksum of existing file bytes; request IDs and configuration fingerprints use core/id separately",
		"workbench/export.go":                    "streams the standard SHA-256 file checksum required by verified storage and v1:library:file.sha256; receipt identities use core/id separately",
		"workbench/export_test.go":               "independently verifies the exported binary bytes against their standard SHA-256 checksum",
		"workbench/export_db_test.go":            "verifies the Library storage protocol's standard SHA-256 checksum while testing cross-replica export recovery and downloads",
		"pipelinesteps/settle.go":                "pins pipeline log bytes to the verified streaming Library receipt's standard SHA-256; core/id composition is not the storage checksum",
		"azureblob/direct.go":                    "Azure SharedKey authorization requires HMAC-SHA256 over the canonical HTTP request; core/id does not implement that wire signature",
		"knowledge/seeddata/manifest.go":         "verifies standard SHA-256 of checked-in source and provenance bytes independently against manifest.sha256; row identities remain on core/id, whose composition is not the manifest byte checksum",
		"library/revision_images_db_test.go":     "independently computes the immutable image's standard SHA-256 file receipt to test byte pins across replicas; core/id is not the storage checksum",
		"library/upload_read_file_db_test.go":    "independently verifies uploaded bytes against v1:library:file.sha256 across engines; core/id is not the storage protocol's standard SHA-256 checksum",
		"library/share.go":                       "streams the standard SHA-256 checksum verified storage requires for a shared file's copy and v1:library:file.sha256; share ids use core/id separately",
		"library/share_db_test.go":               "independently computes the standard SHA-256 receipt of shared and copied file bytes across replicas; core/id is not the storage checksum",
		"library/review_applied.go":              "verifies an existing immutable storage receipt against app/library_revision_files.go's raw SHA-256 operation path; core/id uses a different composition and cannot identify already-written blobs",
		"library/review_applied_test.go":         "independently constructs the existing immutable blob receipt protocol for operation and byte-integrity verification",
		"library/review_attachments.go":          "pins exact reference-file bytes in persisted approval receipts using standard SHA-256; core/id is order-independent/idempotent composition, not an interoperable byte-integrity checksum",
		"installation/artifacts_test.go":         "independently computes standard OCI manifest, config and layer SHA-256 digests for the receiving registry protocol fixture",
		"installation/source_capture.go":         "verifies private archive bytes against their immutable storage receipt's standard SHA-256; internal capture identities use core/id",
		"installation/source_capture_test.go":    "independently computes standard SHA-256 fixture receipt checksums for private source archive verification",
		"release/candidate_assembly_metadata.go": "verifies receipt-bound BuildKit metadata bytes against the original upload's standard SHA-256; identifiers use core/id separately",
		"release/candidate_assembly_test.go":     "independently computes standard SHA-256 metadata receipt fixtures for artifact integrity tests",
		"release/candidate_oci_fixture_test.go":  "independently encodes standard OCI content and archive SHA-256 values for preparation integrity tests",
		"ociregistry/verify.go":                  "OCI descriptors and immutable archive receipts require standard SHA-256 over exact bytes, not MemQL identifiers",
		"ociregistry/verify_test.go":             "independently computes OCI fixture digests and artifact receipt SHA-256 values",
		"githubrelease/verify.go":                "GitHub asset digests and immutable file receipts require standard SHA-256 of exact bytes, not MemQL identifiers",
		"githubrelease/verify_test.go":           "independently computes standard SHA-256 release asset fixture receipts",
		"npmregistry/verify.go":                  "verifies npm archive bytes against the immutable Library receipt's standard SHA-256, not a MemQL identifier",
		"npmregistry/publish.go":                 "checks registry tarball readback against the immutable source receipt's standard SHA-256 before confirming publication",
		"npmregistry/publish_test.go":            "independently computes standard SHA-256 npm archive receipts for publication and readback integrity tests",
		"release/candidate_npm_db_test.go":       "constructs immutable Library SHA-256 receipts for the real npm release preparation and publication path",
		"release/build_publish_db_test.go":       "constructs immutable Library SHA-256 receipts and the asset digests GitHub reports for the real many-file publication path",
		// Release artifact digests are standard SHA-256 over the exact blob
		// bytes, independently verifiable with sha256sum and OCI tooling.
		// core/id's content address is a different algorithm/representation.
		// An account export is one file a person checks with sha256sum: the
		// checksum beside its download is the standard SHA-256 of the bytes as
		// stored, taken while they are written. core/id's fingerprint is
		// another algorithm.
		"azureblob/account_exports.go":                  "streams the standard SHA-256 of an account export's exact stored bytes, the checksum shown beside its download and compared with sha256sum; not a MemQL identifier",
		"azureblob/account_exports_test.go":             "independently computes the standard SHA-256 of the staged blocks to check the export stream's digest",
		"accounts/export_run_db_test.go":                "the test's own export stream computes the standard SHA-256 the real one does, and the run's file checksum is checked against the bytes it stored",
		"azureblob/verified_stream.go":                  "verifies externally supplied standard SHA-256 digests of immutable artifact bytes, never MemQL row identifiers",
		"azureblob/receipt_stream.go":                   "verifies external artifact bytes against a provider-version-bound SHA-256 receipt before EOF",
		"azureblob/receipt_stream_test.go":              "independently hashes artifact byte fixtures for receipt-stream integrity checks",
		"pipelinesteps/artifact_snapshot.go":            "computes standard SHA-256 artifact byte digests consumed by the immutable storage and OCI protocols",
		"pipelinesteps/artifact_receipts_test.go":       "independently verifies the streamed bytes against their standard SHA-256 receipt digest; fixture intent IDs use a counter",
		"pipelinesteps/image_build_profile_test.go":     "verifies the exact seccomp file bytes against the SHA-256 in the kubelet Localhost profile path; not a MemQL object identity",
		"pipelinesteps/fleet_artifact_stream.go":        "verifies Cockpit contract 4's standard SHA-256 over exact streamed archive bytes; core/id cannot match the external terminal receipt",
		"pipelinesteps/fleet_artifact_stream_test.go":   "independently computes the standard SHA-256 stream receipt to detect corrupt, duplicated and truncated worker frames",
		"pipelinesteps/fleet_artifact_receipts_test.go": "constructs Cockpit contract 4's standard SHA-256 terminal archive receipt before testing immutable storage receipts",
		"agent/worker/pipeline_artifact_hop_test.go":    "independently checks that the worker's standard SHA-256 terminal receipt matches every binary frame across replicas",
		"pipelinesteps/fleet_test.go":                   "independently verifies native worker artifact bytes against their standard SHA-256 receipt digest; fixture intent IDs use a counter",
		"pipelinesteps/pod_file_live_test.go":           "verifies the exact file bytes carried by a real Kubernetes exec stream against a standard SHA-256 fixture",
		"azureblob/verified_stream_test.go":             "independently computes standard SHA-256 artifact fixtures for the streaming storage protocol",
		"azureblob/verified_stream_azurite_test.go":     "checks real stored artifact bytes against standard SHA-256 digests, including an OCI archive",
		"email/acs.go":                 "Azure Communication Services requires SHA-256 content digests and HMAC-SHA256 request authentication; these are wire signatures, not row IDs",
		"email/acs_test.go":            "Independently verifies ACS's required SHA-256 content hash and HMAC wire signature against the outgoing request",
		"email/acs_operations_test.go": "seeds a stored ACS operation with the body digest acs.go records for a submission (standard SHA-256 of the request bytes, compared on resubmission); not a MemQL row identifier",
		"email/azure_feedback.go":      "correlates sealed ACS mailbox receipts with the persisted campaigns emailDigest protocol (standard SHA-256 of the normalized address); core/id's chained fingerprint cannot match existing consent and suppression digests",
		// Retention archives are recoverable outside MemQL. Their filenames are
		// standard SHA-256 checksums of the gzip bytes, verified with sha256sum
		// before restoring evidence; core/id's chained fingerprint differs.
		"work/operational_retention.go":         "archive filenames expose a standard SHA-256 checksum for independent recovery verification, not a MemQL row identifier",
		"work/operational_retention_db_test.go": "checks that archived filenames match the standard SHA-256 of the uploaded gzip bytes",
		"shopify/connect_callback.go":           "Shopify signs its OAuth callback query with HMAC-SHA256; verification must match the provider's wire algorithm",
		"shopify/connect_callback_test.go":      "constructs signed Shopify callback fixtures using the provider's HMAC-SHA256 protocol",
		"shopify/connect_write.go":              "compares fixed-width SHA-256 digests of pending app secrets in constant time; this is credential comparison, not identifier generation",

		// v1:library:file.sha256 is a REAL SHA-256 hex digest of the stored
		// bytes -- the concept documents it as a dedup hint and integrity
		// check a person can compare against `sha256sum` -- and the one-shot
		// upload route computes it with crypto/sha256 in component/server.
		// The analysis pass stamps the SAME field for chunked uploads
		// (memql#4782, D10), so it must be the same algorithm at the same
		// byte width: a core/id fingerprint would write a value that
		// disagrees with every other producer and consumer of the field.
		"library/analysis.go":             "v1:library:file.sha256 is a wire-format SHA-256 the one-shot route also computes; the chunked stamp must match it byte for byte (memql#4782)",
		"library/analysis_sha256_test.go": "asserts the stamped digest equals crypto/sha256 over the streamed bytes -- the test for the entry above",
		// The SAME field, from a THIRD producer (issue memql#5523). A vision
		// call through the app door stages each image as a v1:library:file, so
		// it fills `sha256` alongside the one-shot route and the analysis
		// pass. Three producers of one field must agree on the algorithm: a
		// core/id fingerprint here would put a value in that column that no
		// `sha256sum` matches and that the dedup hint cannot compare against
		// the other two.
		"agent/worker/app_vision.go": "v1:library:file.sha256 for a staged vision input -- the third producer of the field library/analysis.go's entry describes, and it has to be the same algorithm (memql#5523)",
		// runScript ADDRESSES a script by its content hash and verifies the
		// far side against it, so the digest is a wire-format fact in the
		// strongest sense this list has: it is compared against
		// `v1:library:file.sha256` (the entry above, and therefore the same
		// algorithm at the same byte width), it names the path the script is
		// written to on somebody else's machine, and a person debugging a
		// refusal compares it with `sha256sum`. A core/id fingerprint would
		// be a value nothing else in the system computes, which is exactly
		// what makes a hash mismatch unfalsifiable.
		"skills/runscript.go":                     "runScript addresses a script by content hash and verifies the far side against it; the value is compared with v1:library:file.sha256 and with sha256sum (memql#4970)",
		"skills/runscript_test.go":                "computes the expected digest for the entry above",
		"agent/worker/script_forward_hop_test.go": "the cross-node script hop's fixture computes the same digest the far side is verified against",

		// The installation receiver's saved configuration digest holds
		// values nobody must be able to reverse or forge, so both of these are
		// cryptographic primitives over exact bytes rather than identifiers;
		// core/id composes unkeyed, chained fingerprints and offers neither an
		// HMAC nor a certificate key fingerprint.
		"installation/receiver_reads.go":    "keys each ConfigMap and Secret content digest with HMAC-SHA256 under a key derived from the catalog credential, so a saved plan cannot be used to guess low-entropy Secret values; HMAC needs the raw hash function, and the result is never a shortId or cache key",
		"installation/receiver_renderer.go": "identifies each renderer TLS trust anchor by the standard SHA-256 of its DER subject and SubjectPublicKeyInfo, the X.509 public-key fingerprint kubeadm and RFC 7469 also use; a key fingerprint compared in the saved digest, never a shortId or cache key",
	}

	type violation struct {
		path string
		line int
		text string
	}
	var violations []violation

	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if repowalk.SkipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		// Don't lint the conformance test itself.
		if strings.HasSuffix(path, "sha256_conformance_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if _, ok := allow[rel]; ok {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		for i, line := range strings.Split(string(raw), "\n") {
			trim := strings.TrimSpace(line)
			// Strip line comments for the import-line check; an import
			// statement never has a comment on the import path itself.
			if strings.HasPrefix(trim, "//") {
				continue
			}
			if strings.Contains(line, `"crypto/sha256"`) {
				violations = append(violations, violation{path: rel, line: i + 1, text: trim})
			}
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk: %v", walkErr)
	}

	if len(violations) > 0 {
		t.Errorf("found %d crypto/sha256 imports under integrations/ (use core/id helpers instead):", len(violations))
		for _, v := range violations {
			t.Errorf("  %s:%d  %s", v.path, v.line, v.text)
		}
		t.Logf("\nMigration recipes (see core/id/README.md):\n" +
			"  - Fresh opaque shortId for an instance row -> id.NewShortId()\n" +
			"  - Deterministic content-addressed shortId  -> id.New().MustFromMap(map[string]any{...})\n" +
			"  - Plain content fingerprint (cache key)    -> id.New().FromString(s) or id.New().MustFromMap({...})\n" +
			"If your site genuinely needs raw sha256 (wire-format interop), add it to the allow-list in this test with a justification.")
	}
}
