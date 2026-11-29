package recoverybundle

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Where a bundle is written (design record section 5, "Where it is written,
// and with which credential"): the storage account of the database's own
// backup ObjectStore, in a container of the job's own, with the credential
// mode that ObjectStore already uses. Nothing here branches on the
// environment: the local cluster's ObjectStore names the storage emulator and
// a connection string, a cloud cluster's names a real account and
// inheritFromAzureAD, and the job follows whichever it reads.

// RefusedError says the run will not go on with what it was given: a backend
// other than Azure Blob Storage, a destination barman would misread, a
// credential form this version does not use. Why names what was refused and
// never a value. The subcommand exits 3 on it (design record section 4,
// "Output and exit codes").
type RefusedError struct {
	Why string
}

func (e *RefusedError) Error() string {
	return "recovery bundle: refused: " + e.Why
}

// Destination is the storage account a bundle is written to. ServiceURL is
// the account's blob endpoint, which a workload identity's client is built
// from; a connection string carries its own endpoint, and that one is used
// instead, as barman uses it. Emulator says the destination has the storage
// emulator's form.
type Destination struct {
	Account, ServiceURL string
	Emulator            bool
}

// azureBlobHostSuffix is the suffix barman tests a destination's host
// against (barman/cloud_providers/azure_blob_storage.py).
const azureBlobHostSuffix = ".blob.core.windows.net"

// destinationForms is what a refusal offers instead.
const destinationForms = "https://<account>.blob.core.windows.net/<container>/ on Azure Blob Storage, " +
	"or http://<host>:<port>/<account>/<container> on the storage emulator"

// storageAccountName is Azure's rule for a storage account name, which the
// emulator's devstoreaccount1 keeps too.
var storageAccountName = regexp.MustCompile(`^[a-z0-9]{3,24}$`)

// ParseDestination reads the storage account from an ObjectStore's
// destinationPath by barman's own rule, the one
// deploy/k8s/components/cnpg-db/objectstore.yaml documents and
// TestBackupDestinationSurvivesBarmansEmulatorBranch gates: barman decides
// real Azure from the destination's HOST alone, before it reads any
// credential.
//
//   - A host ending in .blob.core.windows.net is a real account: the account
//     is the host's first label and the container the first path segment.
//     barman reads only the host there, so https, http and azure are one form
//     (the cnpg-db gate's own message recommends the azure spelling), and the
//     service URL is always https.
//   - Any other host is the emulator: the account is the first path segment
//     and the container the second, and the service URL keeps the scheme and
//     the host. A container-only azure://<container>/ falls here, which is the
//     mistake memql#4460 shipped: barman reads it as the emulator, so it is
//     refused naming the host-first rule rather than read as an account.
//   - s3:// and gs:// are other backends, which the job refuses by name
//     (design record section 5).
//
// Every refusal is a *RefusedError and quotes at most the scheme and the
// host: a destinationPath carries no credential in barman's grammar, but a
// SAS query or user info pasted into one would otherwise reach stderr, the
// status record and the owner's alert. A destination with user info is
// refused for that reason; a query is ignored, as barman ignores it.
func ParseDestination(destinationPath string) (Destination, error) {
	u, err := url.Parse(destinationPath)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return Destination{}, &RefusedError{Why: "the ObjectStore's destinationPath is not a URL with a scheme and a host; the forms are " + destinationForms}
	}
	where := u.Scheme + "://" + u.Host // url.Parse lower-cases the scheme
	if u.User != nil {
		return Destination{}, &RefusedError{Why: "the ObjectStore's destinationPath " + where + " carries user info, which no destination of barman's has; the forms are " + destinationForms}
	}
	switch u.Scheme {
	case "s3":
		return Destination{}, &RefusedError{Why: "the ObjectStore's destinationPath " + where +
			" is an S3 destination; the recovery bundle writes to Azure Blob Storage only: " + destinationForms}
	case "gs":
		return Destination{}, &RefusedError{Why: "the ObjectStore's destinationPath " + where +
			" is a Google Cloud Storage destination; the recovery bundle writes to Azure Blob Storage only: " + destinationForms}
	}
	segments := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")

	// u.Host keeps a port, as barman's netloc does (it tests
	// parsed_url.netloc.endswith("blob.core.windows.net"), and Python's netloc
	// keeps the port), so a real host with a port reads as the emulator to
	// barman and here too. The cnpg-db component's gate strips the port before
	// its suffix test; here barman's own reading wins, because barman is what
	// writes the backups beside which the bundles go. For the same reason the
	// suffix is compared as written, as barman's endswith compares it.
	if strings.HasSuffix(u.Host, azureBlobHostSuffix) {
		switch u.Scheme {
		case "https", "http", "azure":
		default:
			return Destination{}, &RefusedError{Why: "the ObjectStore's destinationPath " + where + " uses the scheme " + u.Scheme +
				", which is not Azure Blob Storage's: " + destinationForms}
		}
		if segments[0] == "" {
			return Destination{}, &RefusedError{Why: "the ObjectStore's destinationPath " + where +
				" names no container after the host (barman refuses it too, as \"Please specify a container name\"): " + destinationForms}
		}
		// Azure names a storage account in lower case and DNS reads a host in
		// any case, so a host typed with capitals names the same account.
		account := strings.ToLower(u.Host[:len(u.Host)-len(azureBlobHostSuffix)])
		if !storageAccountName.MatchString(account) {
			return Destination{}, &RefusedError{Why: "the ObjectStore's destinationPath " + where +
				" does not name a storage account in its host (3 to 24 lower-case letters and digits before .blob.core.windows.net)"}
		}
		return Destination{Account: account, ServiceURL: "https://" + account + azureBlobHostSuffix + "/"}, nil
	}

	switch u.Scheme {
	case "http", "https":
	case "azure":
		return Destination{}, &RefusedError{Why: "the ObjectStore's destinationPath " + where +
			" puts a container where the storage account belongs: barman reads the host alone, and reads any host not ending in " +
			azureBlobHostSuffix + " as the storage emulator (memql#4460). Name the account in the host: https://<account>.blob.core.windows.net/<container>/"}
	default:
		return Destination{}, &RefusedError{Why: "the ObjectStore's destinationPath " + where + " uses the scheme " + u.Scheme +
			", which is not Azure Blob Storage's: " + destinationForms}
	}
	if len(segments) < 2 || segments[0] == "" || segments[1] == "" {
		return Destination{}, &RefusedError{Why: "the ObjectStore's destinationPath " + where +
			" reads as the storage emulator (its host does not end in " + azureBlobHostSuffix +
			"), whose path is /<account>/<container>, and it names no container: " + destinationForms}
	}
	account := segments[0]
	if !storageAccountName.MatchString(account) {
		return Destination{}, &RefusedError{Why: "the ObjectStore's destinationPath " + where +
			" reads as the storage emulator (its host does not end in " + azureBlobHostSuffix +
			"), whose first path segment is the storage account, and that segment is not an account name (3 to 24 lower-case letters and digits): " + destinationForms}
	}
	return Destination{Account: account, ServiceURL: u.Scheme + "://" + u.Host + "/" + account + "/", Emulator: true}, nil
}

// CredentialMode is how the job authenticates to the storage account: the
// ObjectStore's own mode, so that the local emulator and a cloud account need
// no branch (design record section 5). ReadObjectStore sets exactly one.
type CredentialMode struct {
	// ConnectionString names the Secret key holding a storage connection
	// string (azureCredentials.connectionString), in the ObjectStore's
	// namespace. NewAzureStore reads an empty Namespace as the namespace it is
	// given.
	ConnectionString *SecretKeyRef
	// WorkloadIdentity is azureCredentials.inheritFromAzureAD: the federated
	// identity of the job's OWN ServiceAccount, never the database's, whose
	// identity can reach the backups (design record decision 9).
	WorkloadIdentity bool
}

// unsupportedAzureForms are the azureCredentials forms barman accepts and this
// version does not use, each with what it is. A storage account key or SAS
// would be one more long-lived secret the job holds, and the default
// credential chain would let whatever the pod's environment carries decide
// which identity writes. storageAccount is not among them: barman takes the
// account from the destination's host and never reads it, so beside
// inheritFromAzureAD it changes nothing.
var unsupportedAzureForms = []struct{ field, what string }{
	{"storageKey", "a storage account key"},
	{"storageSasToken", "a SAS token"},
	{"useDefaultAzureCredentials", "the default Azure credential chain"},
}

// ReadObjectStore is the job's one read of the ObjectStore it writes beside:
// spec.configuration.destinationPath, the credential mode from
// spec.configuration.azureCredentials, and spec.retentionPolicy as written
// (empty when absent; ParseRetention judges it). It reads no Secret.
//
//   - s3Credentials or googleCredentials, beside Azure's or not, is another
//     backend: *RefusedError (exit 3), named.
//   - An azureCredentials form this version does not use, or two forms at
//     once, is a *RefusedError naming them.
//   - The ObjectStore missing or forbidden, the Barman Cloud plugin not
//     installed, or no destinationPath or usable credential: a
//     *PrerequisiteError (exit 4) naming what is missing.
func ReadObjectStore(ctx context.Context, api API, namespace, name string) (destinationPath string, mode CredentialMode, retention string, err error) {
	if !validNamespace(namespace) || !validName(name) {
		return "", CredentialMode{}, "", errors.New("the ObjectStore's namespace or name is not a valid name")
	}
	version, err := requireGroup(ctx, api, groupBarman, "the Barman Cloud plugin, whose ObjectStore holds the backups")
	if err != nil {
		return "", CredentialMode{}, "", err
	}
	where := namespace + "/" + name
	obj, err := getObject(ctx, api, collectionPath(groupBarman, version, "objectstores", namespace)+"/"+name)
	if err != nil {
		return "", CredentialMode{}, "", prerequisite(err,
			"the ObjectStore "+where+" does not exist",
			"the ObjectStore "+where+" cannot be read (403 Forbidden): ClusterRole memql-recovery-bundle-read must grant get on objectstores and be bound in namespace "+namespace)
	}
	conf := mapOf(field(obj, "spec", "configuration"))
	switch {
	case conf["s3Credentials"] != nil:
		return "", CredentialMode{}, "", &RefusedError{Why: "the ObjectStore " + where +
			" keeps its backups in Amazon S3 (spec.configuration.s3Credentials); the recovery bundle writes to Azure Blob Storage only"}
	case conf["googleCredentials"] != nil:
		return "", CredentialMode{}, "", &RefusedError{Why: "the ObjectStore " + where +
			" keeps its backups in Google Cloud Storage (spec.configuration.googleCredentials); the recovery bundle writes to Azure Blob Storage only"}
	}
	destinationPath = str(conf["destinationPath"])
	if destinationPath == "" {
		return "", CredentialMode{}, "", &PrerequisiteError{What: "the ObjectStore " + where + " names no spec.configuration.destinationPath"}
	}
	mode, err = credentialMode(conf, namespace, where)
	if err != nil {
		return "", CredentialMode{}, "", err
	}
	return destinationPath, mode, str(field(obj, "spec", "retentionPolicy")), nil
}

// credentialMode reads azureCredentials. barman's own validation allows one
// credential; when an object carries two anyway, the job refuses rather than
// guess which one barman uses.
func credentialMode(conf map[string]any, namespace, where string) (CredentialMode, error) {
	raw, present := conf["azureCredentials"]
	az, ok := raw.(map[string]any)
	if !present || raw == nil {
		return CredentialMode{}, &PrerequisiteError{What: "the ObjectStore " + where +
			" names no credential (spec.configuration.azureCredentials); the job uses the ObjectStore's own, a connectionString or inheritFromAzureAD"}
	}
	if !ok {
		return CredentialMode{}, &PrerequisiteError{What: "the ObjectStore " + where + " has a spec.configuration.azureCredentials that is not an object"}
	}
	var unsupported []string
	for _, f := range unsupportedAzureForms {
		if v, set := az[f.field]; set && v != nil && v != false {
			unsupported = append(unsupported, f.what+" (azureCredentials."+f.field+")")
		}
	}
	if len(unsupported) > 0 {
		return CredentialMode{}, &RefusedError{Why: "the ObjectStore " + where + " authenticates to Azure with " +
			strings.Join(unsupported, " and ") +
			"; this version of the recovery bundle uses only azureCredentials.connectionString or azureCredentials.inheritFromAzureAD"}
	}
	inherit, _ := az["inheritFromAzureAD"].(bool)
	cs := az["connectionString"]
	switch {
	case cs != nil && inherit:
		return CredentialMode{}, &RefusedError{Why: "the ObjectStore " + where +
			" names two credentials, azureCredentials.connectionString and azureCredentials.inheritFromAzureAD; barman uses one, and the job will not guess which"}
	case cs != nil:
		sel := mapOf(cs)
		ref := SecretKeyRef{Namespace: namespace, Secret: str(sel["name"]), Key: str(sel["key"])}
		if err := ref.check(); err != nil {
			return CredentialMode{}, &PrerequisiteError{What: "the azureCredentials.connectionString of ObjectStore " + where +
				" does not name a Secret and a key: " + err.Error()}
		}
		return CredentialMode{ConnectionString: &ref}, nil
	case inherit:
		return CredentialMode{WorkloadIdentity: true}, nil
	}
	fields := make([]string, 0, len(az))
	for k := range az {
		fields = append(fields, k)
	}
	slices.Sort(fields)
	has := "nothing"
	if len(fields) > 0 {
		has = strings.Join(fields, ", ")
	}
	return CredentialMode{}, &PrerequisiteError{What: "the azureCredentials of ObjectStore " + where +
		" names neither a connectionString nor inheritFromAzureAD: true (it has " + has + ")"}
}
