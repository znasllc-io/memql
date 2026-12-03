package calls

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
	"github.com/znasllc-io/memql/integrations/email"
)

const cameraReportConcept = "v1:calls:cameraReportAddress"

type cameraNoticeRecord struct {
	Key, GrantID, RoomID, Kind, Status string
	At                                 time.Time
}

type cameraReportState struct {
	SecretName, Masked, Status   string
	PendingSecret, PendingMasked string
	CodeDigest                   string
	CodeExpiresAt                time.Time
	CodeAttempts                 int
	CodeDay                      string
	CodeSent                     int
	Blocked                      bool
	Notifications                []cameraNoticeRecord `json:",omitempty"`
}

type cameraReportRow struct {
	ID, SiteID, KeyID, AccountID string
	Version                      time.Time
	State                        cameraReportState
}

func cameraReportID(siteID, keyID string) string {
	return callrules.HistoryDigest(nil, "camera-report-address", siteID, keyID)[:32]
}

func (s *Store) cameraReport(ctx context.Context, owner, siteAccount, siteID, keyID string) (*cameraReportRow, error) {
	rowID := cameraReportID(siteID, keyID)
	call, err := langparser.RenderCall("callsCameraReportAddressById", map[string]any{"id": rowID})
	rows, err := s.readAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, "the report address metadata", call, err)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	row := &cameraReportRow{ID: rowID, SiteID: siteID, KeyID: keyID, AccountID: memql.BareShortId(rowString(rows[0], "accountId")), Version: rowTime(rows[0], "createdAt")}
	data := rowString(rows[0], "stateData")
	if len(data) > 65536 || json.Unmarshal([]byte(data), &row.State) != nil || row.State.CodeSent < 0 || row.State.CodeSent > 3 || row.State.CodeAttempts < 0 || row.State.CodeAttempts > 10 || len(row.State.Notifications) > 1000 {
		return nil, accountRefusal("report_address_unavailable")
	}
	if row.AccountID == "" {
		row.AccountID = memql.BareShortId(siteAccount)
	}
	return row, nil
}

func (s *Store) saveCameraReport(ctx context.Context, owner, siteAccount string, row *cameraReportRow, now time.Time) error {
	data, err := json.Marshal(row.State)
	if err != nil || len(data) > 65536 {
		return accountRefusal("report_address_unavailable")
	}
	version := memql.VersionTimeAfter(row.Version, now)
	call, err := langparser.RenderCall("saveCallsCameraReportAddress", map[string]any{"rowId": row.ID, "versionTime": versionStamp(version), "siteId": row.SiteID, "keyId": row.KeyID, "stateData": string(data)})
	fence := absent(cameraReportConcept, row.ID)
	if !row.Version.IsZero() {
		fence = at(cameraReportConcept, row.ID, row.Version)
	}
	if err := s.writeAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, fence, "the report address metadata", call, err); err != nil {
		return err
	}
	row.Version = version
	return nil
}

func (s *Service) reportRow(ctx context.Context, site callrules.SiteRef, keyID string) *cameraReportRow {
	return &cameraReportRow{ID: cameraReportID(site.SiteID, keyID), SiteID: site.SiteID, KeyID: keyID, AccountID: site.AccountID, State: cameraReportState{Status: "none"}}
}

func maskReportAddress(address string) string {
	parts := strings.Split(address, "@")
	if len(parts) != 2 {
		return "***"
	}
	local, domain := parts[0], strings.Split(parts[1], ".")
	first := func(value string) string {
		if value == "" {
			return "*"
		}
		return value[:1] + "***"
	}
	maskedDomain := first(domain[0])
	if len(domain) > 1 {
		maskedDomain += "." + domain[len(domain)-1]
	}
	return first(local) + "@" + maskedDomain
}

func (s *Service) reportAddressHolder(ctx context.Context, site callrules.SiteRef, token string) (keyHolder, error) {
	h, err := s.authenticatedKey(ctx, callrules.Session{Site: site, Token: token})
	if err != nil || ctx.Value(agentCallContext{}) != nil || !ownAccountSession(h.row, h.row.KeyID, s.now()) {
		return keyHolder{}, accountRefusal("passkey_required")
	}
	return h, nil
}

func (s *Service) reportAddressAction(ctx context.Context, site callrules.SiteRef, token string, req callrules.AccountRequest) (callrules.AccountResult, error) {
	h, err := s.reportAddressHolder(ctx, site, token)
	if err != nil {
		return callrules.AccountResult{}, err
	}
	if req.Action == "report_address_remove" {
		if req.Email != "" || req.Code != "" {
			return callrules.AccountResult{}, callrules.ErrInvalid
		}
		release, err := s.gates(ctx, accountGate(h.row.KeyID), keyGate(h.row.KeyID))
		if err != nil {
			return callrules.AccountResult{}, err
		}
		row, err := s.store.cameraReport(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, site.SiteID, h.row.KeyID)
		release()
		if err != nil {
			return callrules.AccountResult{}, err
		}
		if row != nil {
			row.State.SecretName, row.State.Masked, row.State.Status, row.State.PendingSecret, row.State.PendingMasked, row.State.CodeDigest, row.State.CodeExpiresAt, row.State.Blocked = "", "", "none", "", "", "", time.Time{}, false
			if err := s.store.saveCameraReport(ctx, site.OwnerUserID, site.AccountID, row, s.now()); err != nil {
				return callrules.AccountResult{}, err
			}
		}
		return s.accountSnapshot(ctx, site, token)
	}
	if req.Action == "report_address_begin" {
		address, valid := callrules.InvitationRecipient(req.Email)
		if !valid || req.Code != "" {
			return callrules.AccountResult{}, callrules.ErrInvalid
		}
		return s.beginReportAddress(ctx, site, h, token, address)
	}
	if req.Action == "report_address_confirm" {
		if req.Email != "" || len(req.Code) != 6 {
			return callrules.AccountResult{}, callrules.ErrInvalid
		}
		return s.confirmReportAddress(ctx, site, token, h, req.Code)
	}
	return callrules.AccountResult{}, callrules.ErrInvalid
}

func (s *Service) beginReportAddress(ctx context.Context, site callrules.SiteRef, h keyHolder, token, address string) (callrules.AccountResult, error) {
	release, err := s.gates(ctx, accountGate(h.row.KeyID), keyGate(h.row.KeyID))
	if err != nil {
		return callrules.AccountResult{}, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	row, err := s.store.cameraReport(fresh, site.OwnerUserID, site.AccountID, site.SiteID, h.row.KeyID)
	if err != nil {
		return callrules.AccountResult{}, err
	}
	if row == nil {
		row = s.reportRow(fresh, site, h.row.KeyID)
	}
	now := s.now()
	day := now.UTC().Format("2006-01-02")
	if row.State.CodeDay != day {
		row.State.CodeDay, row.State.CodeSent = day, 0
	}
	if row.State.CodeSent >= 3 {
		return callrules.AccountResult{}, accountRefusal("report_code_limited")
	}
	var random uint32
	if err := binary.Read(s.random, binary.LittleEndian, &random); err != nil {
		return callrules.AccountResult{}, err
	}
	code := fmt.Sprintf("%06d", random%1000000)
	secretName := "calls.report-address." + row.ID + "." + id.NewShortId()
	if err := s.store.sealSecret(fresh, secretName, address, "Confirmed Callkey watch report address"); err != nil {
		return callrules.AccountResult{}, err
	}
	row.State.PendingSecret, row.State.PendingMasked = secretName, maskReportAddress(address)
	row.State.CodeDigest = callrules.Digest(h.pepper, []byte("report-address:"+row.ID+":"+code))
	row.State.CodeExpiresAt, row.State.CodeAttempts = now.Add(10*time.Minute), 0
	row.State.CodeSent++
	if err := s.store.saveCameraReport(fresh, site.OwnerUserID, site.AccountID, row, now); err != nil {
		return callrules.AccountResult{}, err
	}
	if s.invitationSender == nil {
		return callrules.AccountResult{}, callrules.ErrInvitationUnavailable
	}
	message := email.Message{To: address, Subject: "Your Callkey report address", TextBody: "Confirm this address for Callkey watch reports with this code:\n\n" + code + "\n\nThe code expires in 10 minutes. It is not a link. If you did not ask for it, ignore this email."}
	if err := message.Validate(); err != nil {
		return callrules.AccountResult{}, callrules.ErrInvitationUnavailable
	}
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := s.invitationSender().Send(sendCtx, message, email.SendAs{}); err != nil {
		return callrules.AccountResult{}, callrules.ErrInvitationUnavailable
	}
	return s.accountSnapshot(ctx, site, token)
}

func (s *Service) confirmReportAddress(ctx context.Context, site callrules.SiteRef, token string, h keyHolder, code string) (callrules.AccountResult, error) {
	if _, _, _, err := s.recentlyVerified(ctx, site, token); err != nil {
		return callrules.AccountResult{}, err
	}
	release, err := s.gates(ctx, accountGate(h.row.KeyID), keyGate(h.row.KeyID))
	if err != nil {
		return callrules.AccountResult{}, err
	}
	defer release()
	row, err := s.store.cameraReport(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, site.SiteID, h.row.KeyID)
	if err != nil || row == nil || row.State.PendingSecret == "" {
		return callrules.AccountResult{}, accountRefusal("report_code_invalid")
	}
	now := s.now()
	if row.State.CodeAttempts >= 10 || !now.Before(row.State.CodeExpiresAt) || callrules.Digest(h.pepper, []byte("report-address:"+row.ID+":"+code)) != row.State.CodeDigest {
		if row.State.CodeAttempts < 10 {
			row.State.CodeAttempts++
		}
		_ = s.store.saveCameraReport(ctx, site.OwnerUserID, site.AccountID, row, now)
		return callrules.AccountResult{}, accountRefusal("report_code_invalid")
	}
	row.State.SecretName, row.State.Masked, row.State.Status = row.State.PendingSecret, row.State.PendingMasked, "confirmed"
	row.State.PendingSecret, row.State.PendingMasked, row.State.CodeDigest, row.State.CodeExpiresAt, row.State.CodeAttempts, row.State.Blocked = "", "", "", time.Time{}, 0, false
	if err := s.store.saveCameraReport(ctx, site.OwnerUserID, site.AccountID, row, now); err != nil {
		return callrules.AccountResult{}, err
	}
	return s.accountSnapshot(ctx, site, token)
}

func (s *Service) reportAddressFeedback(ctx context.Context, site callrules.SiteRef, keyID, address string) error {
	release, err := s.gates(ctx, accountGate(keyID), keyGate(keyID))
	if err != nil {
		return err
	}
	defer release()
	row, err := s.store.cameraReport(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, site.SiteID, keyID)
	if err != nil || row == nil {
		return err
	}
	current, currentOK := callrules.InvitationRecipient(address)
	if !currentOK || row.State.SecretName == "" {
		return nil
	}
	sealed, err := s.store.resolveSecret(ctx, row.State.SecretName)
	if err != nil {
		return err
	}
	sealedAddress, sealedOK := callrules.InvitationRecipient(sealed)
	if !sealedOK || sealedAddress != current {
		return nil
	}
	row.State.Blocked, row.State.Status = true, "reconfirmation_required"
	row.State.PendingSecret, row.State.PendingMasked, row.State.CodeDigest, row.State.CodeExpiresAt = "", "", "", time.Time{}
	return s.store.saveCameraReport(ctx, site.OwnerUserID, site.AccountID, row, s.now())
}

const CameraWatchIntentPrefix = "calls-watch-"

var watchMailPolicy = mailPolicy{Scope: "watch", IntentPrefix: CameraWatchIntentPrefix, SiteMinute: 10, SiteDay: 100, RetryDelay: 30 * time.Second}

// ApplyCameraReportFeedback is called only by the authenticated Azure delivery
// receiver. Other sender implementations have no verified feedback path here.
func (s *Service) ApplyCameraReportFeedback(ctx context.Context, report email.AzureDeliveryReport) error {
	if !auth.OriginFromContext(ctx).IsInternal() {
		return accountRefusal("foreign_origin")
	}
	if err := report.Verify(ctx); err != nil {
		return err
	}
	return s.applyCameraReportFeedback(ctx, report)
}

func (s *Service) applyCameraReportFeedback(ctx context.Context, report email.AzureDeliveryReport) error {
	if !strings.HasPrefix(report.DeliveryID, CameraWatchIntentPrefix) || !slices.Contains([]string{"bounced", "suppressed", "quarantined", "filtered-spam"}, report.Status) {
		return nil
	}
	key := strings.TrimPrefix(report.DeliveryID, CameraWatchIntentPrefix)
	call, err := langparser.RenderCall("callsInvitationById", map[string]any{"id": key})
	rows, err := s.store.readAsCluster(auth.ContextWithInternalOrigin(memql.ContextWithFreshRead(ctx)), "the watch notification receipt", call, err)
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return fmt.Errorf("calls: the watch notification receipt is unavailable")
	}
	receipt := rows[0]
	owner, account := memql.BareShortId(rowString(receipt, "ownerUserId")), memql.BareShortId(rowString(receipt, "accountId"))
	roomID, siteID := memql.BareShortId(rowString(receipt, "roomId")), memql.BareShortId(rowString(receipt, "siteId"))
	if owner == "" || roomID == "" || siteID == "" {
		return fmt.Errorf("calls: the watch notification receipt has no call binding")
	}
	room, err := s.store.roomByID(auth.ContextWithInternalOrigin(ctx), owner, account, roomID)
	if err != nil || room == nil || room.SiteID != siteID || room.KeyID == "" {
		return fmt.Errorf("calls: the watch notification call binding is unavailable")
	}
	return s.reportAddressFeedback(ctx, callrules.SiteRef{OwnerUserID: owner, AccountID: account, SiteID: siteID}, room.KeyID, report.Email)
}

type cameraNoticeAuthority struct {
	room    *roomRow
	grant   *delegationRow
	viewing *cameraViewingRow
	now     time.Time
}

// cameraNotifyAuthority serves the initial check and both delivery authorizations;
// the latter re-read current authority under the gates rather than trusting the queued request.
func (s *Service) cameraNotifyAuthority(ctx context.Context, sess callrules.Session, req callrules.CameraNotifyRequest, now time.Time) (*cameraNoticeAuthority, error) {
	held, _, err := s.session(ctx, sess.Site, sess.Token, now)
	if err != nil {
		return nil, err
	}
	seat, room, err := s.seatAndRoom(ctx, sess.Site.OwnerUserID, sess.Site.AccountID, held)
	if err != nil || seat == nil || room == nil || room.ID != req.RoomID || seat.JoinedAt.IsZero() || seat.Kind != string(callrules.KindAgent) {
		return nil, callrules.ErrNotFound
	}
	if room.open() && !seat.occupying() {
		return nil, accountRefusal("agent_admission_closed")
	}
	if !room.open() && (room.EndedAt.IsZero() || now.After(room.EndedAt.Add(time.Hour))) {
		return nil, accountRefusal("notify_call_closed")
	}
	grant, err := s.store.delegation(ctx, sess.Site.OwnerUserID, sess.Site.AccountID, agentContextGrant(ctx))
	if err != nil || grant == nil || grant.SiteID != sess.Site.SiteID || grant.KeyID != room.KeyID || !grant.State.RevokedAt.IsZero() || !now.Before(grant.State.Request.ExpiresAt) || !slices.Contains(grant.State.Request.Scopes, "notify") || req.Kind == "alert" && !grant.State.Request.NotifyAlerts {
		return nil, accountRefusal("notify_not_approved")
	}
	policy, err := s.store.PolicyFor(ctx, sess.Site.OwnerUserID, sess.Site.AccountID, sess.Site.SiteID)
	if err != nil || !policy.CameraWatch {
		return nil, accountRefusal("camera_watch_disabled")
	}
	viewing, err := s.store.cameraViewing(ctx, sess.Site.OwnerUserID, sess.Site.AccountID, sess.Site.SiteID, room.ID)
	if err != nil || viewing == nil || viewing.State.GrantID != grant.ID || viewing.State.AgentSeatID != seat.ID {
		return nil, accountRefusal("notify_no_viewing")
	}
	return &cameraNoticeAuthority{room: room, grant: grant, viewing: viewing, now: now}, nil
}

func (s *Service) cameraNotify(ctx context.Context, sess callrules.Session, req callrules.CameraNotifyRequest) (callrules.CameraNotifyResult, error) {
	none := callrules.CameraNotifyResult{}
	if !callrules.ValidCameraNotifyRequest(req) {
		return none, callrules.ErrInvalid
	}
	authority, err := s.cameraNotifyAuthority(ctx, sess, req, s.now())
	if err != nil {
		return none, err
	}
	room, grant, viewing := authority.room, authority.grant, authority.viewing
	now := authority.now
	row, err := s.store.cameraReport(ctx, sess.Site.OwnerUserID, sess.Site.AccountID, sess.Site.SiteID, room.KeyID)
	if err != nil || row == nil || row.State.Status != "confirmed" || row.State.Blocked || row.State.SecretName == "" {
		return none, accountRefusal("report_address_required")
	}
	key := callrules.HistoryDigest(nil, "camera-notify", grant.ID, req.IdempotencyKey)
	release, err := s.gates(ctx, accountGate(room.KeyID), keyGate(room.KeyID))
	if err != nil {
		return none, err
	}
	defer release()
	authorize := func(ctx context.Context) error {
		fresh := memql.ContextWithFreshRead(ctx)
		current, err := s.cameraNotifyAuthority(fresh, sess, req, s.now())
		if err != nil {
			return err
		}
		room, grant, viewing, now = current.room, current.grant, current.viewing, current.now
		row, err = s.store.cameraReport(fresh, sess.Site.OwnerUserID, sess.Site.AccountID, sess.Site.SiteID, room.KeyID)
		if err != nil || row == nil || row.State.Status != "confirmed" || row.State.Blocked || row.State.SecretName == "" {
			return accountRefusal("report_address_required")
		}
		for _, existing := range row.State.Notifications {
			if existing.Key == key {
				return nil
			}
		}
		count, today := 0, 0
		var last *cameraNoticeRecord
		day := now.UTC().Format("2006-01-02")
		for i := range row.State.Notifications {
			existing := &row.State.Notifications[i]
			if existing.RoomID == room.ID {
				count++
			}
			if existing.At.UTC().Format("2006-01-02") == day {
				today++
			}
			if existing.GrantID == grant.ID && (last == nil || existing.At.After(last.At)) {
				last = existing
			}
		}
		if count >= 12 || today >= 30 {
			return accountRefusal("notify_limited")
		}
		if last != nil && now.Sub(last.At) < 5*time.Minute && !(req.Kind == "report" && last.Kind == "alert") {
			return accountRefusal("notify_limited")
		}
		row.State.Notifications = append(row.State.Notifications, cameraNoticeRecord{Key: key, GrantID: grant.ID, RoomID: room.ID, Kind: req.Kind, Status: "attempting", At: now})
		return s.store.saveCameraReport(fresh, sess.Site.OwnerUserID, sess.Site.AccountID, row, now)
	}
	build := func(ctx context.Context) (email.Message, error) {
		address, err := s.store.resolveSecret(ctx, row.State.SecretName)
		if err != nil {
			return email.Message{}, err
		}
		return cameraReportMessage(ctx, s, *room, viewing, req, address)
	}
	answer, err := s.deliverInvitation(ctx, watchMailPolicy, sess.Site, room.ID, roomGate(room.ID), key, authorize, build)
	if err != nil {
		if callrules.ReasonOf(err) == "notify_limited" {
			return callrules.CameraNotifyResult{Status: "limited", Address: row.State.Masked, Reason: "notify_limited"}, nil
		}
		return none, err
	}
	status := answer.Status
	if status == "unknown" {
		status = "uncertain"
	}
	current, err := s.store.cameraReport(memql.ContextWithFreshRead(ctx), sess.Site.OwnerUserID, sess.Site.AccountID, sess.Site.SiteID, room.KeyID)
	if err != nil || current == nil {
		return none, err
	}
	for i := range current.State.Notifications {
		receipt := &current.State.Notifications[i]
		if receipt.Key == key && receipt.Status != status {
			receipt.Status = status
			if err := s.store.saveCameraReport(ctx, sess.Site.OwnerUserID, sess.Site.AccountID, current, s.now()); err != nil {
				return none, err
			}
			break
		}
	}
	return callrules.CameraNotifyResult{Status: status, Address: row.State.Masked}, nil
}

func cameraReportMessage(ctx context.Context, s *Service, room roomRow, viewing *cameraViewingRow, req callrules.CameraNotifyRequest, address string) (email.Message, error) {
	clock, err := s.readCameraClock(ctx, viewing.ID)
	if err != nil && !strings.Contains(err.Error(), "no rows") {
		return email.Message{}, err
	}
	kind := "report"
	if req.Kind == "alert" {
		kind = "alert"
	}
	subject := "Callkey watch " + kind + ": " + callTitle(room.Title, room.OpenedAt) + ", " + nowDate(room.OpenedAt)
	var body strings.Builder
	fmt.Fprintf(&body, "From your agent %s, for your call %q.\n", viewing.State.AgentName, callTitle(room.Title, room.OpenedAt))
	body.WriteString("Written by an AI agent from still pictures. It can be wrong.\nCallkey did not check it.\n\nWhat Callkey recorded\n")
	fmt.Fprintf(&body, "  Viewing    %s to %s, one still every %d seconds, %d stills\n", viewing.State.OpenedAt.UTC().Format(time.RFC3339), viewing.State.UpdatedAt.UTC().Format(time.RFC3339), viewing.State.IntervalSeconds, clock.ServedCount)
	for _, gap := range viewing.State.Gaps {
		until := gap.Until.UTC().Format(time.RFC3339)
		if gap.Until.IsZero() {
			until = "ongoing"
		}
		fmt.Fprintf(&body, "  Camera off %s to %s\n", gap.From.UTC().Format(time.RFC3339), until)
	}
	fmt.Fprintf(&body, "\nWhat %s wrote\n  %s\n\nCallkey keeps no pictures and no copy of this text. If someone may be in\ndanger, call your local emergency number. To stop these emails, remove\nyour report address in Settings or turn off reports for this agent.\n", viewing.State.AgentName, req.Text)
	message := email.Message{To: address, Subject: subject, TextBody: body.String()}
	return message, message.Validate()
}

func nowDate(value time.Time) string {
	if value.IsZero() {
		return time.Now().UTC().Format("2 Jan 2006")
	}
	return value.UTC().Format("2 Jan 2006")
}
