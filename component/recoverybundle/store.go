package recoverybundle

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The bundle's blob store (design record section 4, "Sealing and writing"):
// one container beside the database's backups, written once per name, read
// back, listed for retention and pruned. Store is the seam the nightly run
// writes through; NewAzureStore (store_azure.go) is the one implementation,
// and the run's tests put an in-memory one in its place.

// Store holds bundles in one container.
//
// Put never overwrites: a name already taken is ErrExists and the blob there
// is left as it was, so a second run the same night, or a retry whose first
// attempt landed, cannot replace a bundle. Get returns the whole blob, which a
// bundle's limit (MaxFileBytes) bounds. List returns every blob in the
// container with its metadata and creation time. Delete of a blob already gone
// is not a failure.
type Store interface {
	EnsureContainer(ctx context.Context) error
	Put(ctx context.Context, name string, data []byte, meta map[string]string) error
	Get(ctx context.Context, name string) ([]byte, error)
	List(ctx context.Context) ([]BlobInfo, error)
	Delete(ctx context.Context, name string) error
}

// ErrExists is Put's answer when the name is taken.
var ErrExists = errors.New("recovery bundle: a blob with that name already exists")

// BlobInfo is one listed blob. Created is the service's creation time, zero
// when it reported none; Metadata keys are lower-case, as Put writes them, and
// nil when the blob has none.
type BlobInfo struct {
	Name     string
	Created  time.Time
	Metadata map[string]string
	Size     int64
}

// The metadata every bundle carries, so retention can tell bundles apart by
// key without opening one (design record section 4) and a person browsing the
// container can see the pairing. Values are what the night recorded: the key
// fingerprint (16 hex), the paired backup's id (empty when unpaired) and the
// sealing time in RFC 3339.
const (
	MetadataKeyFingerprint = "keyfingerprint"
	MetadataBackupID       = "backupid"
	MetadataCreatedAt      = "createdat"
)

// bundleName is the shape BlobName gives a name: the sealing time, two
// hyphens, a name-safe backup id or "none" (with an attempt number from the
// second attempt on, which the id's own alphabet already covers), and .mrb.
// Retention considers no blob of any other name, so nothing a person puts in
// the container is deleted, even a file that ends in .mrb.
var bundleName = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{6}Z--[A-Za-z0-9._-]{1,70}\.mrb$`)

const (
	// bundleSuffix ends every bundle's name.
	bundleSuffix = ".mrb"
	// blobNameTime is the sealing time in a name: fixed width, so names sort
	// by time to the second.
	blobNameTime = "2006-01-02T150405Z"
	// unpaired stands in a name for the backup id of a night that pairs with
	// no backup.
	unpaired = "none"
	// maxBackupIDInName bounds what a backup id adds to a name.
	maxBackupIDInName = 64
)

// BlobName is a bundle's name: its sealing time in UTC, the paired backup's id
// and, from the second attempt at one name on, the attempt, for example
// 2026-11-26T031640Z--20261126T030006.mrb or
// 2026-11-26T031640Z--none-2.mrb. Names sort by time, and the time and the
// backup id are all a name says (design record section 13: they are in the
// clear).
//
// A backup id is the Backup object's status.backupId, which whoever may write
// Backups can set, so it is kept to letters, digits, '.', '_' and '-' (any
// other byte becomes '_') and to 64 bytes: a bundle's name stays one blob at
// the container's top level, ending in .mrb.
func BlobName(createdAt time.Time, backupID string, attempt int) string {
	id := nameSafe(backupID)
	if id == "" {
		id = unpaired
	}
	name := createdAt.UTC().Format(blobNameTime) + "--" + id
	if attempt > 1 {
		name += "-" + strconv.Itoa(attempt)
	}
	return name + bundleSuffix
}

func nameSafe(s string) string {
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < maxBackupIDInName; i++ {
		switch c := s[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
			b.WriteByte(c)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}
