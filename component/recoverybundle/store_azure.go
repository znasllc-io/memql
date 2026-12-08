package recoverybundle

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
)

// The Store on Azure Blob Storage (design record section 5). The client lives
// here rather than in integrations/azureblob: that package builds its client
// from MEMQL_AZURE_STORAGE_CONNECTION_STRING, an environment variable, while
// this job's credential is the ObjectStore's, read through the Kubernetes API,
// and its writes are create-only.
//
// No error this file returns carries the SDK's text where that text could
// carry a credential. azcore's ResponseError quotes the service's whole answer
// body, which a service may echo a request into; net/http's own error for a
// request that got no answer quotes the request's URL, which under a SAS
// connection string carries the signature. So a failure keeps the operation,
// the HTTP status and the service's error code, and drops the rest
// (storeFailure); and as a second line, any text that is kept has the
// connection string's AccountKey and SAS taken out by value.

// webhookVariables are what the Azure workload identity webhook injects into a
// pod labelled azure.workload.identity/use: "true" whose ServiceAccount
// carries azure.workload.identity/client-id.
var webhookVariables = []string{"AZURE_CLIENT_ID", "AZURE_TENANT_ID", "AZURE_FEDERATED_TOKEN_FILE"}

// workloadIdentityMissing is the prerequisite when they are not all there. An
// empty variable counts as missing: azidentity reads one set to "" as set
// (os.LookupEnv) and fails later with a message about tenant ids.
const workloadIdentityMissing = "workload identity is not set up for this ServiceAccount"

// azureSetup is the engine capability that makes the container and the job's
// identity (design record section 5).
const azureSetup = "scripts/deploy/recovery-bundle-azure.sh"

// containerName is Azure's rule for a container name: 3 to 63 lower-case
// letters, digits and single hyphens, beginning and ending with a letter or a
// digit. A name outside it is refused before it can reach a URL.
var containerName = regexp.MustCompile(`^[a-z0-9](-?[a-z0-9])*$`)

func validContainer(s string) bool {
	return len(s) >= 3 && len(s) <= 63 && containerName.MatchString(s)
}

// NewAzureStore builds the store for container in dest's account, with the
// ObjectStore's credential mode. It reaches the blob service only when a
// method is called.
//
//   - A connection string is read through the API from the Secret key the
//     ObjectStore names, in namespace when the reference names none, and the
//     client is built from it, so its own endpoint (on the local emulator, a
//     BlobEndpoint naming the account as its host) decides where the store
//     writes, as it decides where barman does.
//   - Workload identity is azidentity's credential for the job's own
//     ServiceAccount, and the client is built from dest.ServiceURL. Without
//     the webhook's three variables it is a *PrerequisiteError; on the
//     emulator's form it is a *RefusedError, since barman's emulator path
//     takes only a connection string, and a token is never offered to a host
//     that is not Azure Blob Storage's.
//   - A container name Azure would refuse is a *RefusedError, before anything
//     is read.
func NewAzureStore(ctx context.Context, api API, namespace string, dest Destination, mode CredentialMode, container string) (Store, error) {
	s, err := newAzureStore(ctx, api, namespace, dest, mode, container, nil)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// newAzureStore is NewAzureStore with the SDK's client options, which tests
// set to take no retries.
func newAzureStore(ctx context.Context, api API, namespace string, dest Destination, mode CredentialMode, container string, opts *azblob.ClientOptions) (*azureStore, error) {
	if !validContainer(container) {
		return nil, &RefusedError{Why: "the container name is not one Azure accepts (3 to 63 lower-case letters, digits and single hyphens, beginning and ending with a letter or digit)"}
	}
	switch {
	case mode.ConnectionString != nil && mode.WorkloadIdentity:
		return nil, &RefusedError{Why: "the credential mode names both a connection string and workload identity"}
	case mode.ConnectionString != nil:
		return connectionStringStore(ctx, api, namespace, dest, *mode.ConnectionString, container, opts)
	case mode.WorkloadIdentity:
		if dest.Emulator {
			return nil, &RefusedError{Why: "workload identity on the storage emulator's form of destination: barman's emulator path takes only a connection string, and the job offers a token to no host but Azure Blob Storage's"}
		}
		for _, v := range webhookVariables {
			if os.Getenv(v) == "" {
				return nil, &PrerequisiteError{What: workloadIdentityMissing}
			}
		}
		cred, err := azidentity.NewWorkloadIdentityCredential(nil)
		if err != nil {
			return nil, &PrerequisiteError{What: workloadIdentityMissing}
		}
		client, err := azblob.NewClient(dest.ServiceURL, cred, opts)
		if err != nil {
			return nil, fmt.Errorf("a blob client for storage account %s: %w", dest.Account, err)
		}
		return &azureStore{client: client, container: container, account: dest.Account}, nil
	}
	return nil, &PrerequisiteError{What: "no credential for the storage account: the ObjectStore names neither a connection string nor inheritFromAzureAD"}
}

func connectionStringStore(ctx context.Context, api API, namespace string, dest Destination, ref SecretKeyRef, container string, opts *azblob.ClientOptions) (*azureStore, error) {
	if ref.Namespace == "" {
		ref.Namespace = namespace
	}
	if err := ref.check(); err != nil {
		return nil, fmt.Errorf("the connection string's Secret key reference: %w", err)
	}
	raw, err := secretKeyValue(ctx, api, ref, "the storage connection string")
	if err != nil {
		return nil, err
	}
	// A value pasted into a Secret often ends in a newline, which the SDK's
	// parser would keep as part of the last field.
	cs := strings.TrimSpace(string(raw))
	client, err := azblob.NewClientFromConnectionString(cs, opts)
	if err != nil {
		// The SDK's parse errors are fixed sentences today; one that ever
		// quoted its input would quote the key, so none is passed on.
		return nil, &PrerequisiteError{What: ref.String() + " is not a storage connection string" +
			" (key=value pairs separated by semicolons: AccountName and AccountKey, or BlobEndpoint and SharedAccessSignature)"}
	}
	account := connectionStringField(cs, "AccountName")
	if account == "" {
		account = dest.Account
	}
	return &azureStore{client: client, container: container, account: account, secrets: credentialFragments(cs)}, nil
}

// secretKeyValue reads one key of one Secret through the API, as the master
// key is read (collect.go): a GET of the Secret, its data[key]
// base64-decoded. Errors name the place and nothing about the value, not even
// its length.
func secretKeyValue(ctx context.Context, api API, ref SecretKeyRef, what string) ([]byte, error) {
	secret := ref.Namespace + "/" + ref.Secret
	obj, err := getObject(ctx, api, "/api/v1/namespaces/"+ref.Namespace+"/secrets/"+ref.Secret)
	if err != nil {
		return nil, prerequisite(err,
			"the Secret "+secret+", which holds "+what+", does not exist",
			"the Secret "+secret+", which holds "+what+", cannot be read (403 Forbidden): bind ClusterRole memql-recovery-bundle-read in namespace "+ref.Namespace)
	}
	enc, ok := mapOf(obj["data"])[ref.Key].(string)
	if !ok {
		return nil, &PrerequisiteError{What: "the Secret " + secret + ", which holds " + what + ", has no key " + ref.Key}
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return nil, &PrerequisiteError{What: ref.String() + " is not valid base64 in the API's answer"}
	}
	return raw, nil
}

// connectionStringField is one field of a connection string, parsed as the
// SDK parses it (internal/shared.ParseConnectionString): ';'-separated
// key=value pairs, keys case-sensitive.
func connectionStringField(cs, key string) string {
	for _, part := range strings.Split(strings.TrimRight(cs, ";"), ";") {
		if k, v, ok := strings.Cut(part, "="); ok && k == key {
			return v
		}
	}
	return ""
}

// credentialFragments is what of a connection string no error may carry: the
// account key, and the SAS with its signature in each spelling a URL gives it.
func credentialFragments(cs string) []string {
	var out []string
	add := func(s string) {
		if len(s) >= 8 {
			out = append(out, s, url.QueryEscape(s), url.PathEscape(s))
		}
	}
	add(connectionStringField(cs, "AccountKey"))
	if sas := connectionStringField(cs, "SharedAccessSignature"); sas != "" {
		add(sas)
		if q, err := url.ParseQuery(sas); err == nil {
			add(q.Get("sig"))
		}
		for _, p := range strings.Split(sas, "&") {
			if v, ok := strings.CutPrefix(p, "sig="); ok {
				add(v)
			}
		}
	}
	return out
}

// azureStore is the Store over one container.
type azureStore struct {
	client    *azblob.Client
	container string
	// account names the storage account in messages: the connection string's
	// AccountName when it has one, else the destination's.
	account string
	// secrets is what an error's text must never carry (credentialFragments).
	secrets []string
}

var _ Store = (*azureStore)(nil)

// EnsureContainer makes sure the container exists, creating it when the
// credential allows (the emulator's key does; production's identity, which
// holds a role on that one container, does not need to). It reads first, so a
// night in production makes no request that fails.
//
// A container the credential may neither read nor create is a
// *PrerequisiteError naming the container and the setup step. It cannot be
// told from a container that does not exist: a role scoped to a container
// that is not there cannot exist either, so Azure answers 403 to both.
func (s *azureStore) EnsureContainer(ctx context.Context) error {
	cc := s.client.ServiceClient().NewContainerClient(s.container)
	_, err := cc.GetProperties(ctx, nil)
	switch status := responseStatus(err); {
	case err == nil:
		return nil
	case bloberror.HasCode(err, bloberror.AuthenticationFailed) || status == http.StatusUnauthorized:
		return &PrerequisiteError{What: "storage account " + s.account + " refuses this credential (" + statusText(err, s.secrets) + ")"}
	case status != http.StatusNotFound && status != http.StatusForbidden:
		return s.failure("reading container "+s.container, err)
	}
	absent := responseStatus(err) == http.StatusNotFound
	_, err = cc.Create(ctx, nil)
	switch {
	case err == nil, bloberror.HasCode(err, bloberror.ContainerAlreadyExists):
		return nil
	case responseStatus(err) == http.StatusForbidden:
		// Azure gives one answer to several causes, so the message names each:
		// the setup not run, a role it granted not yet in effect (assignments
		// take minutes to reach the storage service), or the account's network
		// rules refusing this pod.
		const causes = ": the Azure setup capability, " + azureSetup + ", which creates the container and gives the job's identity Storage Blob Data Contributor on it," +
			" has not been run for this installation, or a role it granted has not taken effect yet (that can take a few minutes; the next night retries)," +
			" or the storage account's network rules refuse this pod"
		if absent {
			return &PrerequisiteError{What: "the container " + s.container + " does not exist in storage account " + s.account +
				", and this credential may not create it (" + statusText(err, s.secrets) + ")" + causes}
		}
		return &PrerequisiteError{What: "the container " + s.container + " in storage account " + s.account +
			" is out of this credential's reach (" + statusText(err, s.secrets) + " to read it and to create it)" + causes}
	}
	return s.failure("creating container "+s.container, err)
}

// Put writes a new blob, never over an existing one: the request carries
// If-None-Match: *, and the service's refusal of a taken name (409
// BlobAlreadyExists, or 412 ConditionNotMet or LeaseIdMissing) is ErrExists,
// leaving what is there untouched. Every 409 and 412 is ErrExists, so a
// refusal that names the blob some other way is never a write the caller
// thinks failed for a passing reason; the error keeps the status and code, so
// the rarer 409s (a container being deleted) still say what they were. The
// metadata is written exactly as given.
//
// Data over MaxFileBytes is refused, which is a bundle's limit and also keeps
// UploadBuffer on its one-request path (up to 256 MiB, blockblob
// MaxUploadBlobBytes): above that it stages blocks and commits them with
// options that drop the access conditions (azblob v1.8.2,
// getCommitBlockListOptions), and the commit would overwrite.
func (s *azureStore) Put(ctx context.Context, name string, data []byte, meta map[string]string) error {
	if err := checkBlobName(name); err != nil {
		return err
	}
	if len(data) > MaxFileBytes {
		return fmt.Errorf("blob storage: writing %s/%s: %d bytes is more than the %d MiB a bundle may be", s.container, name, len(data), MaxFileBytes>>20)
	}
	metadata := make(map[string]*string, len(meta))
	for k, v := range meta {
		metadata[k] = to.Ptr(v)
	}
	_, err := s.client.UploadBuffer(ctx, s.container, name, data, &azblob.UploadBufferOptions{
		HTTPHeaders: &blob.HTTPHeaders{BlobContentType: to.Ptr("application/octet-stream")},
		Metadata:    metadata,
		AccessConditions: &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{
			IfNoneMatch: to.Ptr(azcore.ETagAny),
		}},
	})
	switch status := responseStatus(err); {
	case err == nil:
		return nil
	case status == http.StatusConflict || status == http.StatusPreconditionFailed:
		return fmt.Errorf("%w: %s/%s (%s)", ErrExists, s.container, name, statusText(err, s.secrets))
	}
	return s.failure("writing "+s.container+"/"+name, err)
}

// Get reads a whole blob, refusing one larger than a bundle may be before
// reading it.
func (s *azureStore) Get(ctx context.Context, name string) ([]byte, error) {
	if err := checkBlobName(name); err != nil {
		return nil, err
	}
	op := "reading " + s.container + "/" + name
	resp, err := s.client.DownloadStream(ctx, s.container, name, nil)
	if err != nil {
		return nil, s.failure(op, err)
	}
	body := resp.NewRetryReader(ctx, nil)
	defer body.Close()
	tooLarge := fmt.Errorf("blob storage: %s: the blob is larger than the %d MiB a bundle may be", op, MaxFileBytes>>20)
	if resp.ContentLength != nil && *resp.ContentLength > MaxFileBytes {
		return nil, tooLarge
	}
	data, err := io.ReadAll(io.LimitReader(body, MaxFileBytes+1))
	if err != nil {
		return nil, s.failure(op, err)
	}
	if len(data) > MaxFileBytes {
		return nil, tooLarge
	}
	return data, nil
}

// listPagesBound stops a service that never stops handing out continuation
// markers; a container of nightly bundles is a few pages at most.
const listPagesBound = 10_000

// List reads every blob in the container, following the pager to the end,
// with its metadata (keys lower-cased), creation time and size.
func (s *azureStore) List(ctx context.Context) ([]BlobInfo, error) {
	pager := s.client.NewListBlobsFlatPager(s.container, &azblob.ListBlobsFlatOptions{
		Include: azblob.ListBlobsInclude{Metadata: true},
	})
	out := []BlobInfo{}
	for page := 1; pager.More(); page++ {
		if page > listPagesBound {
			return nil, fmt.Errorf("blob storage: listing %s: still handing out pages after %d", s.container, listPagesBound)
		}
		resp, err := pager.NextPage(ctx)
		if err != nil {
			return nil, s.failure("listing "+s.container+", page "+strconv.Itoa(page), err)
		}
		if resp.Segment == nil {
			continue
		}
		for _, it := range resp.Segment.BlobItems {
			if it == nil || it.Name == nil {
				continue
			}
			b := BlobInfo{Name: *it.Name}
			if p := it.Properties; p != nil {
				if p.CreationTime != nil {
					b.Created = *p.CreationTime
				}
				if p.ContentLength != nil {
					b.Size = *p.ContentLength
				}
			}
			for k, v := range it.Metadata {
				if v == nil {
					continue
				}
				if b.Metadata == nil {
					b.Metadata = map[string]string{}
				}
				b.Metadata[strings.ToLower(k)] = *v
			}
			out = append(out, b)
		}
	}
	return out, nil
}

// Delete removes a blob. One already gone is not a failure: retention lists,
// then deletes, and another run may have pruned in between. A blob with
// snapshots is left, and the refusal returned: a snapshot is something a
// person made, and retention does not decide about it.
func (s *azureStore) Delete(ctx context.Context, name string) error {
	if err := checkBlobName(name); err != nil {
		return err
	}
	_, err := s.client.DeleteBlob(ctx, s.container, name, nil)
	if err == nil || bloberror.HasCode(err, bloberror.BlobNotFound) {
		return nil
	}
	return s.failure("deleting "+s.container+"/"+name, err)
}

// checkBlobName refuses a name that is not one: an empty name would address
// the container itself.
func checkBlobName(name string) error {
	if name == "" || len(name) > 1024 || !utf8.ValidString(name) {
		return errors.New("blob storage: a blob name is 1 to 1024 bytes of UTF-8")
	}
	return nil
}

func (s *azureStore) failure(op string, err error) error {
	return storeFailure(op, err, s.secrets)
}

// blobError is a failed call to the blob service, keeping what a caller and a
// person need (the operation, the HTTP status and the service's error code)
// and none of the SDK's text that could carry a credential. Unwrap gives a
// context's error when the call ended with its context, so errors.Is answers
// for a deadline.
type blobError struct {
	op     string
	status int
	code   string
	detail string // kept text, credentials taken out; for failures with no answer
	cause  error  // a context's error, or nil
}

func (e *blobError) Error() string {
	msg := "blob storage: " + e.op + ": "
	switch {
	case e.status != 0:
		msg += strconv.Itoa(e.status) + " " + http.StatusText(e.status)
		if e.code != "" {
			msg += " (" + e.code + ")"
		}
	default:
		msg += e.detail
	}
	return msg
}

func (e *blobError) Unwrap() error { return e.cause }

// errorCodeShape is a storage error code: Azure's are identifiers such as
// BlobAlreadyExists. A header holding anything else is not passed on.
var errorCodeShape = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,63}$`)

// entraCodes are the AADSTS codes in an Entra ID refusal, which name what is
// wrong with a federation (AADSTS700213: no federated credential matches).
var entraCodes = regexp.MustCompile(`AADSTS[0-9]{1,10}`)

// storeFailure turns an SDK error into one that keeps the operation, the
// status and the error code (see the file comment):
//
//   - an answer from the blob service (*azcore.ResponseError): its status and
//     its error code, if the code has a code's shape; never its body;
//   - a token request Entra ID refused (*azidentity.AuthenticationFailedError
//     with a 4xx other than 408 and 429): a *PrerequisiteError naming the
//     status and the AADSTS codes, because a federation that does not match
//     is the Azure setup's to fix (exit 4), not a passing failure; any other
//     answer from Entra keeps only its status;
//   - a context's end: the context's error, which Unwrap returns;
//   - a request that got no answer (*url.Error): its cause only, never the
//     URL, which under a SAS connection string carries the signature;
//   - anything else: its text, on one line.
//
// Text that is kept has every fragment in secrets taken out, and every sig=,
// AccountKey= and SharedAccessSignature= value, as a second line of defence,
// and only then is cut to one line: cut first, a credential straddling the
// cut would leave a prefix that no longer matches the whole and so survives.
func storeFailure(op string, err error, secrets []string) error {
	var re *azcore.ResponseError
	if errors.As(err, &re) {
		return &blobError{op: op, status: re.StatusCode, code: safeCode(re.ErrorCode, secrets)}
	}
	var af *azidentity.AuthenticationFailedError
	if errors.As(err, &af) {
		if af.RawResponse == nil {
			return &blobError{op: op, detail: "the workload identity token request failed: " + firstLine(scrubbed(af.Error(), secrets))}
		}
		status := af.RawResponse.StatusCode
		var found []string
		for _, c := range entraCodes.FindAllString(af.Error(), 8) {
			if !slices.Contains(found, c) {
				found = append(found, c)
			}
		}
		codes := strings.Join(found, ", ")
		if status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests {
			what := op + ": Entra ID refused the workload identity token request (" + strconv.Itoa(status) + " " + http.StatusText(status)
			if codes != "" {
				what += ", " + codes
			}
			return &PrerequisiteError{What: what + "): check the job's managed identity and its federated credential for this ServiceAccount, which the Azure setup capability, " +
				azureSetup + ", creates"}
		}
		return &blobError{op: op, detail: "the workload identity token request failed: " + strconv.Itoa(status) + " " + http.StatusText(status)}
	}
	for _, c := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, c) {
			return &blobError{op: op, detail: c.Error(), cause: c}
		}
	}
	text := err.Error()
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		text = ue.Err.Error()
	}
	return &blobError{op: op, detail: firstLine(scrubbed(text, secrets))}
}

// credentialValue is a sig=, AccountKey= or SharedAccessSignature= value in
// text, wherever it came from.
var credentialValue = regexp.MustCompile(`(?i)(sig=|AccountKey=|SharedAccessSignature=)[^&;\s"'<>]+`)

func scrubbed(text string, secrets []string) string {
	for _, s := range secrets {
		text = strings.ReplaceAll(text, s, "<credential>")
	}
	return credentialValue.ReplaceAllString(text, "${1}<credential>")
}

// firstLine is text up to its first line break, at most 512 bytes: SDK
// messages run to many lines, and an error here goes into a one-line envelope
// and the status record.
func firstLine(text string) string {
	if i := strings.IndexAny(text, "\r\n"); i >= 0 {
		text = text[:i]
	}
	if len(text) > 512 {
		text = text[:512]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	return strings.TrimSpace(text)
}

// responseStatus is the HTTP status of an answer from the blob service, or 0.
func responseStatus(err error) int {
	var re *azcore.ResponseError
	if errors.As(err, &re) {
		return re.StatusCode
	}
	return 0
}

// statusText is an answer's status and error code, as a message shows them.
func statusText(err error, secrets []string) string {
	var re *azcore.ResponseError
	if !errors.As(err, &re) {
		return "no answer"
	}
	text := strconv.Itoa(re.StatusCode) + " " + http.StatusText(re.StatusCode)
	if code := safeCode(re.ErrorCode, secrets); code != "" {
		text += ", " + code
	}
	return text
}

// safeCode is the service's error code if it has a code's shape and holds no
// fragment of the credential; else nothing. The code arrives in a header the
// service chose, so it is text like any other: a key with no '+' or '/' in it
// has a code's shape.
func safeCode(code string, secrets []string) string {
	if !errorCodeShape.MatchString(code) || scrubbed(code, secrets) != code {
		return ""
	}
	return code
}
