package calls

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

const phoneRecordConcept = "v1:calls:phoneRecord"

type phoneRow struct {
	ID, SiteID, OwnerUserID, AccountID, KeyID, Kind    string
	Provider, ExternalID, Address, RoomID, OperationID string
	WorkPending                                        bool
	StateData                                          string
	Version                                            time.Time
}

func phoneOperationID(site, key, kind, nonce string) string {
	return callrules.HistoryDigest(nil, "phone-operation", site, key, kind, nonce)[:32]
}
func phoneConsentID(site, key, address string) string {
	return callrules.HistoryDigest(nil, "phone-consent", site, key, address)[:32]
}

func phoneRowFrom(value map[string]any) (*phoneRow, error) {
	row := &phoneRow{
		ID: memql.BareShortId(rowString(value, "id")), SiteID: memql.BareShortId(rowString(value, "siteId")),
		OwnerUserID: memql.BareShortId(rowString(value, "ownerUserId")), AccountID: memql.BareShortId(rowString(value, "accountId")),
		KeyID: memql.BareShortId(rowString(value, "keyId")), Kind: rowString(value, "kind"), Provider: rowString(value, "provider"),
		ExternalID: rowString(value, "externalId"), Address: rowString(value, "address"), RoomID: rowString(value, "roomId"),
		OperationID: rowString(value, "operationId"), WorkPending: rowBool(value, "workPending"),
		StateData: rowString(value, "stateData"), Version: rowTime(value, "createdAt"),
	}
	if row.ID == "" || row.SiteID == "" || row.OwnerUserID == "" || row.KeyID == "" || row.Version.IsZero() || len(row.StateData) > 1<<20 || !json.Valid([]byte(row.StateData)) {
		return nil, errors.New("calls: stored phone record is invalid")
	}
	switch row.Kind {
	case "number", "message", "call", "port", "consent":
	default:
		return nil, errors.New("calls: stored phone record kind is invalid")
	}
	return row, nil
}

func phoneRows(values []map[string]any) ([]phoneRow, error) {
	out := make([]phoneRow, 0, len(values))
	for _, value := range values {
		row, err := phoneRowFrom(value)
		if err != nil {
			return nil, err
		}
		out = append(out, *row)
	}
	return out, nil
}

func (s *Store) phoneRecordByID(ctx context.Context, owner, siteAccount, id string) (*phoneRow, error) {
	call, err := langparser.RenderCall("callsPhoneRecordById", map[string]any{"id": memql.BareShortId(id)})
	rows, err := s.readAs(ctx, owner, siteAccount, "the phone record", call, err)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return phoneRowFrom(rows[0])
}

func (s *Store) phoneRecordsForKey(ctx context.Context, owner, siteAccount, key, kind string) ([]phoneRow, error) {
	call, err := langparser.RenderCall("callsPhoneRecordsForKey", map[string]any{"keyId": memql.BareShortId(key), "kind": kind})
	rows, err := s.readAs(ctx, owner, siteAccount, "the phone account records", call, err)
	if err != nil {
		return nil, err
	}
	return phoneRows(rows)
}

func (s *Store) phoneRecordByOperation(ctx context.Context, owner, siteAccount, key, kind, operation string) (*phoneRow, error) {
	call, err := langparser.RenderCall("callsPhoneRecordByOperation", map[string]any{"keyId": memql.BareShortId(key), "kind": kind, "operationId": operation})
	rows, err := s.readAs(ctx, owner, siteAccount, "the phone operation", call, err)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return phoneRowFrom(rows[0])
}

func (s *Store) phoneRecordByOperationGlobal(ctx context.Context, kind, operation string) (*phoneRow, error) {
	call, err := langparser.RenderCall("callsPhoneRecordByOperationGlobal", map[string]any{"kind": kind, "operationId": operation})
	rows, err := s.readAsCluster(ctx, "the provider phone operation", call, err)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, errors.New("calls: provider phone operation is not unique")
	}
	return phoneRowFrom(rows[0])
}

func (s *Store) phoneRecordsByAddress(ctx context.Context, kind, address string) ([]phoneRow, error) {
	call, err := langparser.RenderCall("callsPhoneRecordsByAddress", map[string]any{"kind": kind, "address": address})
	rows, err := s.readAsCluster(ctx, "the phone address", call, err)
	if err != nil {
		return nil, err
	}
	return phoneRows(rows)
}

func (s *Store) phoneRecordByExternalID(ctx context.Context, kind, externalID string) (*phoneRow, error) {
	call, err := langparser.RenderCall("callsPhoneRecordByExternalId", map[string]any{"kind": kind, "externalId": externalID})
	rows, err := s.readAsCluster(ctx, "the provider phone resource", call, err)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, errors.New("calls: provider phone resource is not unique")
	}
	return phoneRowFrom(rows[0])
}

func (s *Store) phoneRecordByRoom(ctx context.Context, room string) (*phoneRow, error) {
	call, err := langparser.RenderCall("callsPhoneRecordByRoom", map[string]any{"roomId": room})
	rows, err := s.readAsCluster(ctx, "the phone media room", call, err)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, errors.New("calls: provider phone room is not unique")
	}
	return phoneRowFrom(rows[0])
}

func (s *Store) phonePendingRecords(ctx context.Context) ([]phoneRow, error) {
	call, err := langparser.RenderCall("callsPhoneRecordsPending", nil)
	rows, err := s.readAsCluster(ctx, "the phone reconciliation inventory", call, err)
	if err != nil {
		return nil, err
	}
	return phoneRows(rows)
}

func validPhoneRow(row phoneRow) bool {
	if row.ID == "" || row.SiteID == "" || row.KeyID == "" || len(row.StateData) == 0 || len(row.StateData) > 1<<20 || !json.Valid([]byte(row.StateData)) || len(row.OperationID) > 128 || len(row.ExternalID) > 256 || len(row.Address) > 32 || len(row.RoomID) > 128 {
		return false
	}
	switch row.Kind {
	case "number", "message", "call", "port", "consent":
		return true
	default:
		return false
	}
}

// savePhoneRecord writes one complete version. The first write proves absence;
// later writes fence on the exact version the native decision read.
func (s *Store) savePhoneRecord(ctx context.Context, row phoneRow, now time.Time, create bool, prior time.Time) error {
	if !validPhoneRow(row) || now.IsZero() || !create && prior.IsZero() {
		return callrules.ErrInvalid
	}
	args := map[string]any{
		"recordId": row.ID, "siteId": memql.BareShortId(row.SiteID), "keyId": memql.BareShortId(row.KeyID), "kind": row.Kind,
		"provider": row.Provider, "externalId": row.ExternalID, "address": row.Address, "roomId": row.RoomID,
		"operationId": row.OperationID, "workPending": row.WorkPending, "stateData": row.StateData,
		"versionTime": versionStamp(now),
	}
	call, err := langparser.RenderCall("saveCallsPhoneRecord", args)
	fence := at(phoneRecordConcept, row.ID, prior)
	if create {
		fence = absent(phoneRecordConcept, row.ID)
	}
	return s.writeAs(ctx, row.OwnerUserID, row.AccountID, fence, "the phone record", call, err)
}

func decodePhoneState[T any](row phoneRow, out *T) error {
	if row.Kind == "" || len(row.StateData) == 0 || json.Unmarshal([]byte(row.StateData), out) != nil {
		return errors.New("calls: stored phone payload is invalid")
	}
	return nil
}
func encodePhoneState[T any](value T) (string, error) {
	data, err := json.Marshal(value)
	if err != nil || len(data) == 0 || len(data) > 1<<20 {
		return "", errors.New("calls: phone payload cannot be stored")
	}
	return string(data), nil
}

func phoneRefusal(reason string) error {
	return callrules.Refuse(callrules.ErrConflict, reason, "Callkey Phone could not complete the request")
}
func phoneInvalid() error { return callrules.ErrInvalid }
func phoneUnavailable() error {
	return callrules.Refuse(callrules.ErrConflict, "phone_unavailable", "Callkey Phone is not configured on this installation")
}
func phoneNotFound() error { return callrules.ErrNotFound }
func phonePermission() error {
	return callrules.Refuse(callrules.ErrForbidden, "phone_scope", "This action is outside the approved phone authority")
}

func cleanPhoneError(err error) string {
	if err == nil {
		return ""
	}
	var providerErr interface{ Error() string }
	if errors.As(err, &providerErr) {
		return strings.TrimSpace(providerErr.Error())
	}
	return "provider operation failed"
}
