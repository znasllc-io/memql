package pipelinerun

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/pipelines"
	"github.com/znasllc-io/memql/core/num"
)

// store_dsl.go -- the production Store, over dsl/pipelines' constructs.
//
// EVERY CONSTRUCT NAME THIS PACKAGE CALLS IS BELOW, and nowhere else: a
// rename in dsl/pipelines is one edit here, and a test reads the .memql files
// and holds every rendered call -- construct and argument names -- to them.
const (
	// Person-facing reads, owner-scoped by their own filters.
	qPipelinesForOwner        = "pipelinesForOwner"        // ()
	qPipelineForOwner         = "pipelineForOwner"         // (pipelineId)
	qPipelineForPackage       = "pipelineForPackage"       // (packageId)
	qPipelineRunsForOwner     = "pipelineRunsForOwner"     // (pipelineId?)
	qPipelineRunForOwner      = "pipelineRunForOwner"      // (runId)
	qPipelineChannelsForOwner = "pipelineChannelsForOwner" // ()
	qPipelineRunView          = "pipelineRunView"          // (runId) -- developer rank, any owner

	// The notify stage's reads of one owner's rows, person-facing like the
	// ones above but made UNDER THAT OWNER'S BORROWED AUTHORITY: the driver
	// that asks has no person on the line, and the owner conjunct in each
	// filter is what decides the rows.
	qPipelineChannelForOwnerByName = "pipelineChannelForOwnerByName" // (name)
	qLibraryFileByID               = "libraryFileById"               // (fileId) -- dsl/library
	qWorkStepsForOwnerRun          = "workStepsForOwnerRun"          // (runId) -- dsl/work
	qArtifactsForRun               = "artifactsForRun"               // (runId) -- dsl/library

	// Server-only reads, every owner's rows, cluster-owner conjunct.
	qPipelinesForRepository      = "pipelinesForRepository"      // (repository)
	qPipelinesPolled             = "pipelinesPolled"             // ()
	qPipelinesForScheduledScan   = "pipelinesForScheduledScan"   // ()
	qPipelineByID                = "pipelineById"                // (pipelineId)
	qPipelineRunsForKey          = "pipelineRunsForKey"          // (runKey)
	qPipelineRunsForPipelineSha  = "pipelineRunsForPipelineSha"  // (pipelineId, sha)
	qPipelineRunsForPipelineTree = "pipelineRunsForPipelineTree" // (pipelineId, treeHash)
	qPipelineRunByCheckRun       = "pipelineRunByCheckRun"       // (repository, checkRunId)
	qPipelineRunsMaintenance     = "pipelineRunsAwaitingMaintenance"
	qPipelineRunsUnfinished      = "pipelineRunsUnfinished" // ()
	qPipelineRunByID             = "pipelineRunById"        // (runId)
	qPipelinesActive             = "pipelinesActive"        // ()

	// Recovery's other read, likewise server-only: concluded runs whose
	// final check run did not land, which it republishes.
	qPipelineRunsCheckRunLost = "pipelineRunsFinalCheckRunUnavailable" // (finishedSince)

	// The notify stage's: one pipeline's runs of one event, to learn whether
	// the run before this one failed.
	qPipelineRunsForPipelineEvent = "pipelineRunsForPipelineEvent" // (pipelineId, event)
	// The opening's read of what a push supersedes, likewise server-only: a
	// pull request's runs that have not finished, every mode (supersede.go).
	qPipelineRunsUnfinishedForPullRequest = "pipelineRunsUnfinishedForPullRequest" // (pipelineId, pullRequest)
	// The push lane's read, likewise server-only: one pipeline's runs of one
	// event that have not finished, every mode (push_lane.go).
	qPipelineRunsUnfinishedForPipelineEvent = "pipelineRunsUnfinishedForPipelineEvent" // (pipelineId, event)

	// The work spine's read of one run's steps (dsl/work), server-only and
	// cluster-owner-conjoined like the reads above: a resumed driver reads the
	// steps its predecessor's journal wrote.
	qWorkStepsForRun = "workStepsForRun" // (runId)
	qWorkRunByID     = "workRunById"     // (runId)

	// Writes, every one @serverOnly.
	mCreatePipeline    = "createPipeline"
	mUpdatePipeline    = "updatePipeline"
	mCreatePipelineRun = "createPipelineRun"
	mUpdatePipelineRun = "updatePipelineRun"

	// The notify stage's channels' writes, likewise @serverOnly.
	mCreatePipelineChannel = "createPipelineChannel"
	mUpdatePipelineChannel = "updatePipelineChannel"

	// Deployables' read of the source a pipeline hangs off (dsl/platform).
	qPackageByID = "packageById" // (packageId)

	// The inbound seam's read of one staged delivery (dsl/platform): the
	// trigger takes the body, the headers and the signature verdict it acts
	// on from the row, never from its own arguments.
	qInboundRequestByID = "inboundRequestById" // (requestId)

	// The outbound seam's two server stagings and its by-id read
	// (dsl/platform), all three @serverOnly: the notify stage stages a delivery
	// as the system actor, with internal origin, and polls the row the
	// outbound worker moves. Both stagings mark the row serverStaged, so the
	// engine refuses every write to it without internal origin, and the state
	// the stage reads is the worker's (the client-reachable stageOutboundRequest
	// is not this package's).
	mStageServerOutboundRequest   = "stageServerOutboundRequest"   // (requestId, medium, target, subject?, body, dedupeKey?, requestedBy?)
	mStageOutboundRequestToSecret = "stageOutboundRequestToSecret" // (requestId, targetSecret, subject?, body, dedupeKey?, requestedBy?)
	qOutboundRequestByID          = "outboundRequestById"          // (requestId)

	// The platform's variable constructs (dsl/platform): an installation-wide
	// setting is a v1:platform:globalVariable row (settings.go). The read is
	// person-facing and the caller's own; the write is the caller's too, and
	// stamped, once the settings capability has admitted them.
	qGlobalVariable    = "globalVariable"    // (name)
	mSetGlobalVariable = "setGlobalVariable" // (id, name, value, description, active)
)

// systemActorName is who the server-only reads are made as:
// auth.SystemActor("pipelines"), a synthetic cluster owner -- which is what
// the reads' `actor.isClusterOwner == true` conjunct tests -- that can never
// own a row.
const systemActorName = "pipelines"

// NewDSLStore is the production Store over engine.
func NewDSLStore(engine Engine) Store { return &dslStore{engine: engine} }

type dslStore struct {
	engine Engine
}

// ---------------------------------------------------------------------------
// The authorities
// ---------------------------------------------------------------------------
//
// Every call is made as one of three actors, and is stamped internal origin or
// not; the two are independent, and the helpers below are where both are
// decided:
//
//   - as the CALLER, unstamped: callerRead, a person-facing read;
//   - as the OWNER of the rows, borrowed: ownerRead, a person-facing read made
//     for a person who is not on the line (unstamped), and ownerWrite, a write
//     (stamped). Both borrow through ownerContext, which marks the borrow as
//     the server's own work for the account of the row it acts for, or marks
//     nothing for a person's wish;
//   - as this package's own SYSTEM actor, stamped: systemRead, a server-only
//     read, and systemWrite, a write to a row with no owner to borrow.
//
// And one write as the CALLER, stamped: SaveSetting, an installation-wide
// setting's row, after the settings capability has admitted the caller
// (settings.go). The row is the deployment's and no person owns it, so there is
// no owner to borrow, and the caller's own actor stays on the write so the row
// records who saved it.
//
// The stamp itself is applied in ONE place, executeInternal.

// callerRead runs a person-facing read under whatever actor ctx carries --
// the caller's. Unstamped: these constructs are not @serverOnly, and the
// owner conjunct in their filters is what decides the rows.
func (s *dslStore) callerRead(ctx context.Context, name string, args map[string]any) ([]map[string]any, error) {
	if s == nil || s.engine == nil {
		return nil, errNoStore
	}
	query, err := render("query", name, args)
	if err != nil {
		return nil, err
	}
	res, err := s.engine.Execute(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("pipelines: %s: %w", name, err)
	}
	return rowsOf(res), nil
}

// systemRead runs a server-only read as this package's own system actor. It
// REPLACES whatever actor ctx carried: a delivery, a schedule or a driver has
// no person behind it, and a person-facing caller that reaches one of these
// has already been judged by an owner-scoped read of its own.
func (s *dslStore) systemRead(ctx context.Context, name string, args map[string]any) ([]map[string]any, error) {
	query, err := render("query", name, args)
	if err != nil {
		return nil, err
	}
	return s.executeInternal(auth.ContextWithSystemActor(ctx, systemActorName), name, query)
}

// ownerContext is THE ONE BORROW this package makes, and the only place it
// marks work as unattended (client approval design, step 1; Task B9): the
// row's owner becomes the actor, and the borrow is then marked as work the
// server does for the account the row records (auth.ContextWithUnattendedAccount).
// In that order, because the mark holds only for the person the context
// carries when it is set.
//
// WHY THE MARK. Nothing changes who owns a row, so a pipeline, its runs and its
// channels keep naming the person who connected them, who may since have been
// removed from the client account the pipeline belongs to, or never placed in
// it. Judged as that person, the client boundary refuses the account's rows:
// a run could not be opened, concluded, recovered or cancelled and would stay
// open for good, and no head, timing or notification would land. Marked, the
// borrow reaches the row's own account as well as everything the owner may
// reach. The mark changes no owner and makes the owner no reader: the same
// person in their own session reads none of it.
//
// A BLANK ACCOUNT MARKS NOTHING, which is how a caller says the borrow is a
// person's wish (a row they file in their own name) or that no row of an
// account is in hand. A BLANK OWNER borrows nothing and marks nothing: ctx
// comes back unchanged, as auth.ContextWithUserActor leaves it, so no mark is
// ever set for whichever actor the caller happened to carry.
//
// Every caller, the row it acts for, and where its account comes from. Each
// account is read off a row in the same call, never taken from a request:
//
//   - ownerWrite, for the Store's writes. CreateRun: the run being opened, its
//     r.AccountID copied from the pipeline row at open (open.go). UpdateRun:
//     the run written, its account read off the run row by fenceRunWrite, or
//     by the caller that read the row fresh under the run's gate and fences
//     with runWriteContext (a claim, the lease's writes, an undriven run's
//     conclusion). UpdatePipeline: the pipeline written, the account of the
//     row its caller read fresh under the repository's gate (the poll's heads,
//     the timing table, connect clearing heads, a disconnect, allowing a
//     channel). A write a person asked for (a re-run, a cancel, a disconnect,
//     allowing a channel) is marked too: that person was judged first, by
//     their own read of the row in their own session.
//   - ownerWrite with "": CreatePipeline, CreateChannel and UpdateChannel, a
//     person connecting a pipeline or saving and archiving a channel of their
//     own. A person's wish, judged as that person: somebody outside a client
//     account must not connect a pipeline or make a channel in it
//     (TestConnectingAPipelineIsJudgedAsThePersonWhoConnects).
//   - ownerRead, for reads in an owner's name. ChannelForOwnerByName from the
//     notifier (dr.p.AccountID) and with "" from a person's own channel save,
//     archive and allow (channels.go); LibraryFileNames from the notifier
//     (dr.p.AccountID); RunDetailRows from a run's page (the run the caller
//     read first).
//   - the driver's own borrows, each with the account of the row whose owner
//     it borrows: a step's and a channel's secrets (secrets.go, notify.go), a
//     report and a repository change (report.go, repository_change.go) with
//     dr.p.AccountID; a repository change's evidence cleanup
//     (repository_cleanup.go) with dr.run.AccountID; a failed run's
//     maintenance goal (maintenance.go) with the run's; a qualification's
//     source fence (qualification.go) with its pipeline's.
//   - A standing stage investigation acts on the person's instruction. It
//     clears the driver's unattended mark and passes "" so current client
//     access governs both admission and the subsequent evidence reads.
//   - retention. A pass reads the producing work journal with "", because it
//     is the owner's own row, which the boundary never hides from them; then
//     the pipeline run and everything after it with the account the engine
//     itself reads off that run (recordedRunAccount, one row per visit:
//     artifact_retention_schedule.go, artifact_retention_legacy.go). An
//     installation preparation's files are cleaned up with "": they are the
//     owner's own Library rows, and no row of an account is in hand.
//
// A NEW CALLER decides whether its borrow is the row's own work or a person's
// wish, says which here, and raises this function's count on the gate's list
// (unattended_callers_test.go at the repository root, which asks the owner's
// decision for every caller). Regression tests: client_boundary_db_test.go;
// TestThePipelinesBorrowIsOneFunction holds every borrow and every run fence of
// the package to this file.
func ownerContext(ctx context.Context, owner, account string) context.Context {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return ctx
	}
	return auth.ContextWithUnattendedAccount(auth.ContextWithUserActor(ctx, owner), account)
}

// ownerWrite runs a write under owner's borrowed authority, marked for the
// account the written row records (ownerContext names who passes which). The
// mutations stamp ownerUserId from the actor, so the actor must BE the owner
// -- and an empty owner is refused here, before anything is written: auth's
// helper leaves ctx untouched for a blank id, which would write the row under
// whichever actor the caller happened to carry.
//
// A NEW CALLER makes a new marked borrow, as a new caller of ownerContext
// does: it decides the same question, says which in ownerContext's list, and
// changes ownerWrite's own count on the gate's list.
func (s *dslStore) ownerWrite(ctx context.Context, owner, account, name string, args map[string]any) error {
	if strings.TrimSpace(owner) == "" {
		return fmt.Errorf("pipelines: %s: the row's owner is unknown, and a pipelines row is written only under its owner's authority", name)
	}
	query, err := render("mutation", name, args)
	if err != nil {
		return err
	}
	_, err = s.executeInternal(ownerContext(ctx, owner, account), name, query)
	return err
}

// ownerRead runs a person-facing read under owner's borrowed authority,
// marked for account (ownerContext), for a caller who is not that person -- a
// driver on an agent replica reading the pipeline owner's channel. UNSTAMPED,
// like callerRead: the construct is not @serverOnly and its owner conjunct
// decides the rows, so the borrowed actor reads exactly what that person
// could, with the marked account added, and a stamp would buy nothing but
// reach. An empty owner is refused for ownerWrite's reason: auth's helper
// leaves ctx untouched for a blank id, and the read would run as whichever
// actor the caller happened to carry. A new caller changes ownerRead's count
// on the gate's list, for ownerWrite's reason.
func (s *dslStore) ownerRead(ctx context.Context, owner, account, name string, args map[string]any) ([]map[string]any, error) {
	owner, err := requireOwner(owner, name)
	if err != nil {
		return nil, err
	}
	return s.callerRead(ownerContext(ctx, owner, account), name, args)
}

// requireOwner is the person a borrowed read is made for, refused when blank.
func requireOwner(owner, call string) (string, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return "", fmt.Errorf("pipelines: %s: the row's owner is unknown, and a person's rows are read only under their own authority", call)
	}
	return owner, nil
}

// systemWrite runs a write as this package's own system actor, for a row with
// no owner to borrow: an outbound row records a deployment delivery and
// declares the operator tier. The synthetic actor carries that authority. It is stamped internal like every write
// here -- both stagings it reaches are @serverOnly, and the outbound write
// guard wants internal origin on a row server code staged. The actor is
// attribution and nothing more: no mutation it reaches stamps an owner from it.
func (s *dslStore) systemWrite(ctx context.Context, name string, args map[string]any) error {
	query, err := render("mutation", name, args)
	if err != nil {
		return err
	}
	_, err = s.executeInternal(auth.ContextWithSystemActor(ctx, systemActorName), name, query)
	return err
}

// ActiveSettingRows implements SettingsStore: every active row carrying name,
// as the CALLER and unstamped -- a variable's row is readable by every caller,
// so nothing is gained by reading it as anyone else -- and fresh, because the
// answer decides which row the save writes and this node's result cache may
// hold a row another replica has since replaced.
func (s *dslStore) ActiveSettingRows(ctx context.Context, name string) ([]SettingRow, error) {
	rows, err := s.callerRead(memql.ContextWithFreshRead(ctx), qGlobalVariable, map[string]any{"name": name})
	if err != nil {
		return nil, err
	}
	out := make([]SettingRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, SettingRow{
			ID:          bareID(rowString(row, "id")),
			Name:        rowString(row, "name"),
			Value:       rowString(row, "value"),
			Description: rowString(row, "description"),
		})
	}
	return out, nil
}

// SaveSetting implements SettingsStore: one setGlobalVariable under the
// CALLER's own actor, stamped internal.
//
// THE STAMP, AND WHAT EARNS IT. A v1:platform:globalVariable row is written by
// a cluster owner or by server code that has authorized its caller and stamps
// internal origin for the write (component/memql
// platform_variable_write_guard.go). The settings capabilities admit a
// developer as well as an owner, so the write is the second kind. It is reached
// only from Integration.saveSetting, downstream of settingsAuthorized in that
// function, and what it can write is bounded there: the name is one of the two
// pipelines settings, the id is that setting's own row, and the value is the
// engine's own encoding of the switches the caller sent. The caller's actor is
// KEPT, so `createdBy` names who saved it. settings_test.go holds the order,
// the actor and the stamp; settings_db_test.go holds that the engine admits it.
func (s *dslStore) SaveSetting(ctx context.Context, row SettingRow) error {
	query, err := render("mutation", mSetGlobalVariable, map[string]any{
		"id":          row.ID,
		"name":        row.Name,
		"value":       row.Value,
		"description": row.Description,
		"active":      true,
	})
	if err != nil {
		return err
	}
	_, err = s.executeInternal(ctx, mSetGlobalVariable, query)
	return err
}

// executeInternal is THE ONE PLACE this package stamps internal origin, and
// it stamps INLINE, as the argument to the one Execute that needs it, so the
// mark dies at that call and no later frame inherits it (memql#2879,
// memql#2989; internal_origin_test.go counts this site). Every server-only
// read and every write funnels through here; the actor was chosen by the
// caller above, which is the whole of what the stamp does NOT decide.
func (s *dslStore) executeInternal(actorCtx context.Context, name, query string) ([]map[string]any, error) {
	if s == nil || s.engine == nil {
		return nil, errNoStore
	}
	res, err := s.engine.Execute(auth.ContextWithInternalOrigin(actorCtx), query)
	if err != nil {
		return nil, fmt.Errorf("pipelines: %s: %w", name, err)
	}
	return rowsOf(res), nil
}

// render is "<kind> <name>(<args>)" through langparser.RenderCall, the one
// renderer for a MemQL call composed in Go: named arguments in sorted order,
// every value JSON-encoded so none can break out of its literal (QuoteString's
// escape set, never %q's). An argument absent from args is not rendered,
// which is how an optional one is omitted.
func render(kind, name string, args map[string]any) (string, error) {
	call, err := langparser.RenderCall(name, args)
	if err != nil {
		return "", fmt.Errorf("pipelines: rendering %s: %w", name, err)
	}
	return kind + " " + call, nil
}

// ---------------------------------------------------------------------------
// Person-facing reads
// ---------------------------------------------------------------------------

func (s *dslStore) PackageForCaller(ctx context.Context, packageID string) (*PackageSource, error) {
	rows, err := s.callerRead(ctx, qPackageByID, map[string]any{"packageId": bareID(packageID)})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	p := packageFromRow(rows[0])
	return &p, nil
}

func (s *dslStore) PipelineForOwner(ctx context.Context, pipelineID string) (*Pipeline, error) {
	return onePipeline(s.callerRead(ctx, qPipelineForOwner, map[string]any{"pipelineId": bareID(pipelineID)}))
}

func (s *dslStore) PipelineForPackage(ctx context.Context, packageID string) (*Pipeline, error) {
	return onePipeline(s.callerRead(ctx, qPipelineForPackage, map[string]any{"packageId": bareID(packageID)}))
}

func (s *dslStore) PipelinesForOwner(ctx context.Context) ([]Pipeline, error) {
	return allPipelines(s.callerRead(ctx, qPipelinesForOwner, nil))
}

func (s *dslStore) RunForOwner(ctx context.Context, runID string) (*Run, error) {
	return oneRun(s.callerRead(ctx, qPipelineRunForOwner, map[string]any{"runId": bareID(runID)}))
}

func (s *dslStore) RunView(ctx context.Context, runID string) (*Run, error) {
	return oneRun(s.callerRead(ctx, qPipelineRunView, map[string]any{"runId": bareID(runID)}))
}

func (s *dslStore) RunDetailRows(ctx context.Context, owner, account, workRunID string) ([]WorkStep, []map[string]any, error) {
	id := bareID(workRunID)
	if id == "" {
		return nil, nil, nil
	}
	rows, err := s.ownerRead(ctx, owner, account, qWorkStepsForOwnerRun, map[string]any{"runId": id})
	if err != nil {
		return nil, nil, err
	}
	steps := make([]WorkStep, 0, len(rows))
	for _, row := range rows {
		steps = append(steps, workStepFromRow(row))
	}
	files, err := s.ownerRead(ctx, owner, account, qArtifactsForRun, map[string]any{"runId": id})
	return steps, files, err
}

func (s *dslStore) RunsForOwner(ctx context.Context, pipelineID string) ([]Run, error) {
	// The pipeline is optional: absent lists every pipeline's runs.
	args := map[string]any{}
	setIfSet(args, "pipelineId", bareID(pipelineID))
	return allRuns(s.callerRead(ctx, qPipelineRunsForOwner, args))
}

func (s *dslStore) ChannelsForOwner(ctx context.Context) ([]Channel, error) {
	return allChannels(s.callerRead(ctx, qPipelineChannelsForOwner, nil))
}

// ---------------------------------------------------------------------------
// Owner-scoped reads, under the owner's borrowed authority
// ---------------------------------------------------------------------------

func (s *dslStore) ChannelForOwnerByName(ctx context.Context, owner, account, name string) (*Channel, error) {
	// The owner is refused first, even when there is nothing to look for: a
	// call that names nobody is a defect to surface, not a read to skip.
	if _, err := requireOwner(owner, qPipelineChannelForOwnerByName); err != nil {
		return nil, err
	}
	// No name is no read: there is no channel to find.
	if name = strings.TrimSpace(name); name == "" {
		return nil, nil
	}
	return oneChannel(s.ownerRead(ctx, owner, account, qPipelineChannelForOwnerByName, map[string]any{"name": name}))
}

// LibraryFileNames reads each file once, however its id is spelled, and keys
// the answer by each id as the caller passed it, trimmed of surrounding space
// -- so the caller looks a name up with the id it asked with, trimmed. A blank
// id asks nothing. A file the owner cannot read comes back as zero rows -- the
// same answer as one that does not exist -- and is left out.
func (s *dslStore) LibraryFileNames(ctx context.Context, owner, account string, ids []string) (map[string]string, error) {
	if _, err := requireOwner(owner, qLibraryFileByID); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(ids))
	read := map[string]string{} // bare id -> name, "" for a file not there
	for _, id := range ids {
		id = strings.TrimSpace(id)
		bare := bareID(id)
		if bare == "" {
			continue
		}
		name, done := read[bare]
		if !done {
			rows, err := s.ownerRead(ctx, owner, account, qLibraryFileByID, map[string]any{"fileId": bare})
			if err != nil {
				return nil, err
			}
			if len(rows) > 0 {
				name = rowString(rows[0], "name")
			}
			read[bare] = name
		}
		if name != "" {
			out[id] = name
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Server-only reads
// ---------------------------------------------------------------------------

// InboundDelivery reads one staged delivery as the pipelines system actor: a
// delivery has no person behind it, and the trigger must read the row
// whoever's webhook staged it.
func (s *dslStore) InboundDelivery(ctx context.Context, requestID string) (*InboundDelivery, error) {
	id := bareID(requestID)
	if id == "" {
		return nil, nil
	}
	rows, err := s.systemRead(ctx, qInboundRequestByID, map[string]any{"requestId": id})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	d := inboundDeliveryFromRow(rows[0])
	return &d, nil
}

func (s *dslStore) PipelinesForRepository(ctx context.Context, repository string) ([]Pipeline, error) {
	return allPipelines(s.systemRead(ctx, qPipelinesForRepository, map[string]any{"repository": normalizeRepository(repository)}))
}

func (s *dslStore) PipelinesPolled(ctx context.Context) ([]Pipeline, error) {
	return allPipelines(s.systemRead(ctx, qPipelinesPolled, nil))
}

func (s *dslStore) PipelinesForScheduledScan(ctx context.Context) ([]Pipeline, error) {
	return allPipelines(s.systemRead(ctx, qPipelinesForScheduledScan, nil))
}

func (s *dslStore) PipelineByID(ctx context.Context, pipelineID string) (*Pipeline, error) {
	return onePipeline(s.systemRead(ctx, qPipelineByID, map[string]any{"pipelineId": bareID(pipelineID)}))
}

func (s *dslStore) RunsForKey(ctx context.Context, runKey string) ([]Run, error) {
	return allRuns(s.systemRead(ctx, qPipelineRunsForKey, map[string]any{"runKey": runKey}))
}

func (s *dslStore) RunsForPipelineSHA(ctx context.Context, pipelineID, sha string) ([]Run, error) {
	return allRuns(s.systemRead(ctx, qPipelineRunsForPipelineSha, map[string]any{
		"pipelineId": bareID(pipelineID),
		"sha":        strings.ToLower(strings.TrimSpace(sha)),
	}))
}

func (s *dslStore) RunsForPipelineTree(ctx context.Context, pipelineID, treeHash string) ([]Run, error) {
	treeHash = strings.TrimSpace(treeHash)
	if treeHash == "" {
		// In the query a blank value equals an absent field, so it would answer
		// every run that never read its tree (the language's absent-value rule).
		return nil, nil
	}
	return allRuns(s.systemRead(ctx, qPipelineRunsForPipelineTree, map[string]any{
		"pipelineId": bareID(pipelineID),
		"treeHash":   treeHash,
	}))
}

func (s *dslStore) RunByCheckRun(ctx context.Context, repository string, checkRunID int64) (*Run, error) {
	if checkRunID <= 0 {
		return nil, nil
	}
	return oneRun(s.systemRead(ctx, qPipelineRunByCheckRun, map[string]any{
		"repository": normalizeRepository(repository),
		"checkRunId": formatID(checkRunID),
	}))
}

func (s *dslStore) RunsAwaitingMaintenance(ctx context.Context) ([]Run, error) {
	return allRuns(s.systemRead(ctx, qPipelineRunsMaintenance, nil))
}

func (s *dslStore) RunsUnfinished(ctx context.Context) ([]Run, error) {
	return allRuns(s.systemRead(ctx, qPipelineRunsUnfinished, nil))
}

func (s *dslStore) RunsUnfinishedForPullRequest(ctx context.Context, pipelineID string, pullRequest int) ([]Run, error) {
	if pullRequest <= 0 {
		return nil, nil
	}
	return allRuns(s.systemRead(ctx, qPipelineRunsUnfinishedForPullRequest, map[string]any{
		"pipelineId":  bareID(pipelineID),
		"pullRequest": int64(pullRequest),
	}))
}

// RunsUnfinishedForPipelineEvent reads one pipeline's unfinished runs of one
// event, whoever owns them: the push lane has no person behind it. A blank
// pipeline or event is no read -- in the query a blank value equals an absent
// field, so it would answer every run that names none.
func (s *dslStore) RunsUnfinishedForPipelineEvent(ctx context.Context, pipelineID string, event pipelines.Event) ([]Run, error) {
	id, ev := bareID(pipelineID), strings.TrimSpace(string(event))
	if id == "" || ev == "" {
		return nil, nil
	}
	return allRuns(s.systemRead(ctx, qPipelineRunsUnfinishedForPipelineEvent, map[string]any{"pipelineId": id, "event": ev}))
}

func (s *dslStore) RunsFinalCheckRunUnavailable(ctx context.Context, since time.Time) ([]Run, error) {
	return allRuns(s.systemRead(ctx, qPipelineRunsCheckRunLost, map[string]any{"finishedSince": formatTime(since)}))
}

func (s *dslStore) RunByID(ctx context.Context, runID string) (*Run, error) {
	return oneRun(s.systemRead(ctx, qPipelineRunByID, map[string]any{"runId": bareID(runID)}))
}

func (s *dslStore) PipelinesActive(ctx context.Context) ([]Pipeline, error) {
	return allPipelines(s.systemRead(ctx, qPipelinesActive, nil))
}

// PreviousRuns reads one pipeline's runs of one event, whoever owns them: a
// driver has no person behind it. A blank pipeline or event is no read.
func (s *dslStore) PreviousRuns(ctx context.Context, pipelineID string, event pipelines.Event) ([]Run, error) {
	id, ev := bareID(pipelineID), strings.TrimSpace(string(event))
	if id == "" || ev == "" {
		return nil, nil
	}
	return allRuns(s.systemRead(ctx, qPipelineRunsForPipelineEvent, map[string]any{"pipelineId": id, "event": ev}))
}

// OutboundStatuses reads each row once, as the system actor, and answers one
// entry per id in the order asked. The outbound row has no owner and its
// by-id read is server-only; a row nothing staged is an entry with no status,
// and a blank id is an empty entry that asks nothing.
//
// EVERY read here is FRESH, whatever the caller's ctx carries: the outbound
// worker moves a row on whichever replica claimed it, so a poll that took this
// node's cached `pending` after another replica stamped `sent` -- or the
// reverse -- would report a delivery wrongly. The marked context is a local of
// this call and goes no further.
func (s *dslStore) OutboundStatuses(ctx context.Context, ids []string) ([]OutboundStatus, error) {
	ctx = memql.ContextWithFreshRead(ctx)
	out := make([]OutboundStatus, 0, len(ids))
	for _, id := range ids {
		id = bareID(id)
		if id == "" {
			out = append(out, OutboundStatus{})
			continue
		}
		rows, err := s.systemRead(ctx, qOutboundRequestByID, map[string]any{"requestId": id})
		if err != nil {
			return nil, err
		}
		status := OutboundStatus{}
		if len(rows) > 0 {
			status = outboundStatusFromRow(rows[0])
		}
		status.ID = id
		out = append(out, status)
	}
	return out, nil
}

// WorkRunRow is one v1:work:run as read, or nil when there is none.
func (s *dslStore) WorkRunRow(ctx context.Context, workRunID string) (map[string]any, error) {
	id := bareID(workRunID)
	if id == "" {
		return nil, nil
	}
	rows, err := s.systemRead(ctx, qWorkRunByID, map[string]any{"runId": id})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

func (s *dslStore) WorkSteps(ctx context.Context, workRunID string) ([]WorkStep, error) {
	id := bareID(workRunID)
	if id == "" {
		return nil, nil
	}
	rows, err := s.systemRead(ctx, qWorkStepsForRun, map[string]any{"runId": id})
	if err != nil {
		return nil, err
	}
	out := make([]WorkStep, 0, len(rows))
	for _, row := range rows {
		out = append(out, workStepFromRow(row))
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Writes
// ---------------------------------------------------------------------------

// CreatePipeline connects a pipeline, or reconnects it: createPipeline is a
// read-merge insert at the derived id, so a second call restates the
// configuration, marks the row active and moves connectedAt, while the
// poll's heads and the timing table survive. Two arguments are ALWAYS sent,
// empty included, because omitting an empty one would keep the previous
// connection's: the allowlist, the owner's answer at connect; and the
// organization, the source's as it is NOW -- a source untied from one must
// untie its pipeline, or that organization's members keep reading and, through
// the account tier, writing it.
//
// UNMARKED: a person connecting a pipeline files it in their own name, and is
// judged as themselves (ownerContext). The account the row names is still the
// one it is written under.
func (s *dslStore) CreatePipeline(ctx context.Context, p Pipeline) error {
	compute := p.Compute
	if compute == "" {
		compute = pipelines.ComputeCluster
	}
	args := map[string]any{
		"pipelineId":     bareID(p.ID),
		"packageId":      bareID(p.PackageID),
		"accountId":      bareID(p.AccountID),
		"name":           p.Name,
		"repository":     normalizeRepository(p.Repository),
		"installationId": formatID(p.InstallationID),
		"credentialId":   bareID(p.CredentialID),
		"delivery":       p.Delivery,
		"compute":        string(compute),
		"secretNames":    stringList(p.SecretNames),
	}
	if p.Status == PipelineQualification {
		args["status"] = PipelineQualification
	}
	setIfSet(args, "defaultBranch", p.DefaultBranch)
	if len(p.ChannelIDs) > 0 {
		args["channelIds"] = stringList(p.ChannelIDs)
	}
	return s.ownerWrite(ctx, p.OwnerUserID, "", mCreatePipeline, args)
}

// UpdatePipeline writes the named fields of patch and nothing else, under the
// owner's borrowed authority marked for account, the account of the pipeline
// row the caller read (ownerContext).
func (s *dslStore) UpdatePipeline(ctx context.Context, owner, account, pipelineID string, patch PipelinePatch) error {
	args := map[string]any{"pipelineId": bareID(pipelineID)}
	setNamed(args, "name", patch.Name)
	setNamed(args, "defaultBranch", patch.DefaultBranch)
	setNamed(args, "delivery", patch.Delivery)
	setNamed(args, "status", patch.Status)
	if patch.Compute != nil {
		args["compute"] = string(*patch.Compute)
	}
	if patch.SecretNames != nil {
		args["secretNames"] = stringList(*patch.SecretNames)
	}
	if patch.ChannelIDs != nil {
		args["channelIds"] = stringList(*patch.ChannelIDs)
	}
	if patch.Heads != nil {
		args["heads"] = stringMap(*patch.Heads)
	}
	if patch.Timings != nil {
		args["timings"] = floatMap(*patch.Timings)
	}
	if patch.TimingsRunID != nil {
		args["timingsRunId"] = bareID(*patch.TimingsRunID)
	}
	if patch.TimingsUpdatedAt != nil {
		args["timingsUpdatedAt"] = formatTimeIfSet(*patch.TimingsUpdatedAt)
	}
	return s.ownerWrite(ctx, owner, account, mUpdatePipeline, args)
}

// CreateRun opens a run with every open-time field. An empty optional field
// is OMITTED rather than written empty: the row is new, so absent is the
// truth, and the mutation stamps conclusion and checkRunState empty itself.
// The borrow is marked for the run's own account, which the opening copied off
// its pipeline (ownerContext).
func (s *dslStore) CreateRun(ctx context.Context, r Run) error {
	if _, err := requireOwner(r.OwnerUserID, mCreatePipelineRun); err != nil {
		return err
	}
	var err error
	ctx, err = s.fenceRunWrite(ctx, r.ID)
	if err != nil {
		return err
	}
	queued := r.QueuedAt
	if queued.IsZero() {
		queued = time.Now().UTC()
	}
	args := map[string]any{
		"runId":      bareID(r.ID),
		"pipelineId": bareID(r.PipelineID),
		"repository": normalizeRepository(r.Repository),
		"sha":        strings.ToLower(strings.TrimSpace(r.SHA)),
		"mode":       string(r.Mode),
		"event":      string(r.Event),
		"runKey":     r.RunKey,
		"attempt":    int64(r.Attempt),
		"trigger":    r.Trigger,
		"status":     r.Status,
		"queuedAt":   formatTime(queued),
	}
	setIfSet(args, "accountId", bareID(r.AccountID))
	setIfSet(args, "rerunOf", bareID(r.RerunOf))
	if r.RerunFailedOnly {
		args["rerunFailedOnly"] = true
	}
	setIfSet(args, "deliveryId", r.DeliveryID)
	setIfSet(args, "inboundRequestId", bareID(r.InboundRequestID))
	setIfSet(args, "headBranch", r.HeadBranch)
	setIfSet(args, "releaseTag", r.ReleaseTag)
	setIfSet(args, "baseSha", strings.ToLower(strings.TrimSpace(r.BaseSHA)))
	setIfSet(args, "title", r.Title)
	setIfSet(args, "version", r.Version)
	if r.Qualification != nil {
		args["qualification"] = r.Qualification
	}
	if r.PolicySnapshot != nil {
		args["policySnapshot"] = r.PolicySnapshot
	}
	setIfSet(args, "conclusion", r.Conclusion)
	setIfSet(args, "refusalCode", r.RefusalCode)
	setIfSet(args, "refusalMessage", r.RefusalMessage)
	setIfSet(args, "refusalScope", r.RefusalScope)
	setIfSet(args, "checkRunId", formatIDIfSet(r.CheckRunID))
	setIfSet(args, "checkRunState", r.CheckRunState)
	setIfSet(args, "finishedAt", formatTimeIfSet(r.FinishedAt))
	if r.PullRequest > 0 {
		args["pullRequest"] = int64(r.PullRequest)
	}
	if len(r.Notes) > 0 {
		args["notes"] = noteList(r.Notes)
	}
	if r.DurationMs > 0 {
		args["durationMs"] = r.DurationMs
	}
	return s.ownerWrite(ctx, r.OwnerUserID, r.AccountID, mCreatePipelineRun, args)
}

// UpdateRun writes the named fields of patch and nothing else, under the
// owner's borrowed authority marked for the account the run row records. That
// account rides the run's fence (runWriteContext), so every caller's fence --
// its own, or the one fenceRunWrite sets from its own read -- names it, and
// this signature, which a dozen callers and the test stores share, did not
// change for it.
func (s *dslStore) UpdateRun(ctx context.Context, owner, runID string, patch RunPatch) error {
	if _, err := requireOwner(owner, mUpdatePipelineRun); err != nil {
		return err
	}
	var err error
	ctx, err = s.fenceRunWrite(ctx, runID)
	if err != nil {
		return err
	}
	args := map[string]any{"runId": bareID(runID)}
	if patch.ReviewEvidence != nil {
		args["reviewEvidence"] = *patch.ReviewEvidence
	}
	if patch.SelectionFacts != nil {
		args["selectionFacts"] = *patch.SelectionFacts
	}
	setNamed(args, "maintenanceState", patch.MaintenanceState)
	setNamed(args, "maintenanceGoalId", patch.MaintenanceGoalID)
	setNamed(args, "maintenanceMessage", patch.MaintenanceMessage)
	setNamed(args, "treeHash", patch.TreeHash)
	setNamed(args, "status", patch.Status)
	setNamed(args, "conclusion", patch.Conclusion)
	setNamed(args, "refusalCode", patch.RefusalCode)
	setNamed(args, "refusalMessage", patch.RefusalMessage)
	setNamed(args, "refusalScope", patch.RefusalScope)
	setNamed(args, "failureCode", patch.FailureCode)
	setNamed(args, "failureMessage", patch.FailureMessage)
	setNamed(args, "checkRunState", patch.CheckRunState)
	setNamed(args, "workRunId", patch.WorkRunID)
	setNamed(args, "driverNodeId", patch.DriverNodeID)
	setNamed(args, "driverLeaseId", patch.DriverLeaseID)
	setNamed(args, "cancelledBy", patch.CancelledBy)
	if patch.CheckRunID != nil {
		args["checkRunId"] = formatIDIfSet(*patch.CheckRunID)
	}
	if patch.Notes != nil {
		args["notes"] = noteList(*patch.Notes)
	}
	if patch.WorkGoalID != nil {
		args["workGoalId"] = bareID(*patch.WorkGoalID)
	}
	if patch.DriverHeartbeatAt != nil {
		args["driverHeartbeatAt"] = formatTimeIfSet(*patch.DriverHeartbeatAt)
	}
	if patch.CancelRequested != nil {
		args["cancelRequested"] = *patch.CancelRequested
	}
	if patch.Stages != nil {
		args["stages"] = stageList(*patch.Stages)
	}
	if patch.StartedAt != nil {
		args["startedAt"] = formatTimeIfSet(*patch.StartedAt)
	}
	if patch.FinishedAt != nil {
		args["finishedAt"] = formatTimeIfSet(*patch.FinishedAt)
	}
	if patch.DurationMs != nil {
		args["durationMs"] = *patch.DurationMs
	}
	return s.ownerWrite(ctx, owner, runAccountFor(ctx, runID), mUpdatePipelineRun, args)
}

// CreateChannel writes a channel at the caller's id, as its owner. An empty
// optional field is OMITTED rather than written empty: the row is new, so
// absent is the truth, and the mutation stamps ownerUserId and `active` itself.
//
// A blank id is refused here: `string!` means present, not non-empty, and the
// engine answers an empty id by minting one -- a channel its writer never
// learns the id of, and so can never allow a pipeline on.
//
// UNMARKED, as UpdateChannel is: a channel is saved and archived by the person
// whose channel it is, in their own name, and they are judged as themselves
// (ownerContext).
func (s *dslStore) CreateChannel(ctx context.Context, c Channel) error {
	if bareID(c.ID) == "" {
		return fmt.Errorf("pipelines: %s: a channel needs an id", mCreatePipelineChannel)
	}
	args := map[string]any{
		"channelId": bareID(c.ID),
		"name":      c.Name,
		"kind":      c.Kind,
	}
	setIfSet(args, "accountId", bareID(c.AccountID))
	setIfSet(args, "secretRef", c.SecretRef)
	if len(c.Recipients) > 0 {
		args["recipients"] = stringList(c.Recipients)
	}
	return s.ownerWrite(ctx, c.OwnerUserID, "", mCreatePipelineChannel, args)
}

// UpdateChannel writes the named fields of patch and nothing else. The owner it
// is given is attribution, not a check that the channel is theirs: the caller
// proves that with an owner-scoped read first (see Store).
func (s *dslStore) UpdateChannel(ctx context.Context, owner, channelID string, patch ChannelPatch) error {
	args := map[string]any{"channelId": bareID(channelID)}
	setNamed(args, "name", patch.Name)
	setNamed(args, "kind", patch.Kind)
	setNamed(args, "secretRef", patch.SecretRef)
	setNamed(args, "status", patch.Status)
	if patch.Recipients != nil {
		args["recipients"] = stringList(*patch.Recipients)
	}
	return s.ownerWrite(ctx, owner, "", mUpdatePipelineChannel, args)
}

// StageNotification stages one outbound row as the system actor, through a
// server staging that marks it serverStaged. A row naming a secret goes
// through stageOutboundRequestToSecret, which stamps the medium and the
// secret:<NAME> descriptor itself, so a row naming a secret names no Target
// (validate refuses one beside it): its target is the descriptor and never a
// URL. Any other row -- an email -- goes through stageServerOutboundRequest.
// An optional field nobody set is omitted.
func (s *dslStore) StageNotification(ctx context.Context, n NotificationRequest) error {
	if err := n.validate(); err != nil {
		return err
	}
	args := map[string]any{"requestId": bareID(n.RequestID), "body": n.Body}
	setIfSet(args, "subject", n.Subject)
	setIfSet(args, "dedupeKey", n.DedupeKey)
	setIfSet(args, "requestedBy", n.RequestedBy)
	if secret := strings.TrimSpace(n.TargetSecret); secret != "" {
		args["targetSecret"] = secret
		return s.systemWrite(ctx, mStageOutboundRequestToSecret, args)
	}
	args["medium"] = strings.TrimSpace(n.Medium)
	args["target"] = strings.TrimSpace(n.Target)
	return s.systemWrite(ctx, mStageServerOutboundRequest, args)
}

// ---------------------------------------------------------------------------
// Argument values
// ---------------------------------------------------------------------------
//
// Every collection is built NON-NIL here: RenderCall JSON-encodes, and a nil
// slice or map encodes as `null`, a spelling the parser refuses (edition 2026)
// and a type no concept field accepts.

// setIfSet puts a string argument only when it is not blank: an optional
// field nobody set is omitted, never written empty.
func setIfSet(args map[string]any, name, value string) {
	if strings.TrimSpace(value) != "" {
		args[name] = value
	}
}

// setNamed puts a patch field when the patch names it, its empty value
// included -- that is how a read-merge write clears a field.
func setNamed(args map[string]any, name string, value *string) {
	if value != nil {
		args[name] = *value
	}
}

func stringList(values []string) []string {
	out := make([]string, 0, len(values))
	return append(out, values...)
}

func stringMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// floatMap is a timing table as an argument. A NaN or an infinity has no JSON
// spelling and would refuse the whole write, so such an entry is dropped: an
// unmeasured package weighs pipelines.UnknownSeconds at the next split, which
// is the truth about it.
func floatMap(m map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(m))
	for k, v := range m {
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			out[k] = v
		}
	}
	return out
}

func noteList(notes []Note) []Note {
	out := make([]Note, 0, len(notes))
	return append(out, notes...)
}

func stageList(stages []StageSummary) []StageSummary {
	out := make([]StageSummary, 0, len(stages))
	return append(out, stages...)
}

// formatID renders a GitHub id the concepts store as text.
func formatID(v int64) string { return strconv.FormatInt(v, 10) }

func formatIDIfSet(v int64) string {
	if v <= 0 {
		return ""
	}
	return formatID(v)
}

func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// formatTimeIfSet is "" for the zero time rather than year one: a datetime
// nobody set is not a date.
func formatTimeIfSet(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return formatTime(t)
}

// constructOf names the construct a rendered call addresses, for a test or a
// log line.
func constructOf(query string) string {
	q := strings.TrimSpace(query)
	if _, rest, ok := strings.Cut(q, " "); ok {
		q = rest
	}
	if i := strings.IndexByte(q, '('); i > 0 {
		return strings.TrimSpace(q[:i])
	}
	return q
}

// normalizeRepository is the one spelling a repository is matched in.
func normalizeRepository(repository string) string {
	return strings.ToLower(strings.TrimSpace(repository))
}

// ---------------------------------------------------------------------------
// Reading rows back
// ---------------------------------------------------------------------------

// rowsOf normalises whatever the engine handed back into flat rows: a shaped
// query's projected rows (every read here is shaped), a bundle's nodes with
// their payload lifted to the top, or a builtin's node map. A copy of the
// shape component/packages' memqlRows reads, kept here rather than shared
// for the reason that one gives: fifteen lines over a wire type that does not
// change, in packages at different tiers.
func rowsOf(res *memql.ExecuteResult) []map[string]any {
	if res == nil {
		return nil
	}
	switch v := res.OutputPayload().(type) {
	case *memqlv1.GraphBundle:
		if v == nil {
			return nil
		}
		out := make([]map[string]any, 0, len(v.GetNodes()))
		for _, n := range v.GetNodes() {
			if n == nil {
				continue
			}
			row := map[string]any{"id": n.GetId(), "concept": n.GetConcept()}
			if payload := n.GetPayload(); payload != nil {
				for k, val := range payload.AsMap() {
					if _, intrinsic := row[k]; !intrinsic {
						row[k] = val
					}
				}
			}
			out = append(out, row)
		}
		return out
	case map[string]memorynodes.MemoryNode:
		return flattenRows(memql.MaterializeRows(v))
	case []map[string]any:
		return flattenRows(v)
	case []any:
		out := make([]map[string]any, 0, len(v))
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return flattenRows(out)
	case map[string]any:
		if rows, ok := v["rows"].([]any); ok {
			out := make([]map[string]any, 0, len(rows))
			for _, item := range rows {
				if m, ok := item.(map[string]any); ok {
					out = append(out, m)
				}
			}
			return flattenRows(out)
		}
		return flattenRows([]map[string]any{v})
	}
	return nil
}

// flattenRows lifts a nested `payload` object to the top of each row, the
// intrinsics (id, createdAt) winning over a payload key of the same name.
func flattenRows(rows []map[string]any) []map[string]any {
	for i, row := range rows {
		payload, ok := row["payload"].(map[string]any)
		if !ok {
			continue
		}
		flat := make(map[string]any, max(len(row), len(payload)))
		for k, v := range payload {
			flat[k] = v
		}
		for k, v := range row {
			if k != "payload" {
				flat[k] = v
			}
		}
		rows[i] = flat
	}
	return rows
}

func oneChannel(rows []map[string]any, err error) (*Channel, error) {
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	c := channelFromRow(rows[0])
	return &c, nil
}

func allChannels(rows []map[string]any, err error) ([]Channel, error) {
	if err != nil {
		return nil, err
	}
	out := make([]Channel, 0, len(rows))
	for _, row := range rows {
		out = append(out, channelFromRow(row))
	}
	return out, nil
}

func onePipeline(rows []map[string]any, err error) (*Pipeline, error) {
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	p := pipelineFromRow(rows[0])
	return &p, nil
}

func allPipelines(rows []map[string]any, err error) ([]Pipeline, error) {
	if err != nil {
		return nil, err
	}
	out := make([]Pipeline, 0, len(rows))
	for _, row := range rows {
		out = append(out, pipelineFromRow(row))
	}
	return out, nil
}

func oneRun(rows []map[string]any, err error) (*Run, error) {
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	r := runFromRow(rows[0])
	return &r, nil
}

func allRuns(rows []map[string]any, err error) ([]Run, error) {
	if err != nil {
		return nil, err
	}
	out := make([]Run, 0, len(rows))
	for _, row := range rows {
		out = append(out, runFromRow(row))
	}
	return out, nil
}

func pipelineFromRow(row map[string]any) Pipeline {
	compute := pipelines.Compute(rowString(row, "compute"))
	if compute == "" {
		compute = pipelines.ComputeCluster
	}
	return Pipeline{
		ID:               bareID(rowString(row, "id")),
		OwnerUserID:      rowString(row, "ownerUserId"),
		AccountID:        bareID(rowString(row, "accountId")),
		PackageID:        bareID(rowString(row, "packageId")),
		Name:             rowString(row, "name"),
		Repository:       normalizeRepository(rowString(row, "repository")),
		DefaultBranch:    rowString(row, "defaultBranch"),
		InstallationID:   rowID(row, "installationId"),
		CredentialID:     bareID(rowString(row, "credentialId")),
		Delivery:         rowString(row, "delivery"),
		Compute:          compute,
		Status:           rowString(row, "status"),
		SecretNames:      rowStrings(row, "secretNames"),
		ChannelIDs:       rowStrings(row, "channelIds"),
		Heads:            rowStringMap(row, "heads"),
		Timings:          rowFloatMap(row, "timings"),
		TimingsRunID:     bareID(rowString(row, "timingsRunId")),
		TimingsUpdatedAt: rowTime(row, "timingsUpdatedAt"),
		ConnectedAt:      rowTime(row, "connectedAt"),
	}
}

func runFromRow(row map[string]any) Run {
	policySnapshot, _ := row["policySnapshot"].(map[string]any)
	qualification, _ := row["qualification"].(map[string]any)
	selectionFacts, _ := row["selectionFacts"].(map[string]any)
	reviewEvidence, _ := row["reviewEvidence"].(map[string]any)
	r := Run{
		SelectionFacts:     selectionFacts,
		ReviewEvidence:     reviewEvidence,
		MaintenanceState:   rowString(row, "maintenanceState"),
		MaintenanceGoalID:  rowString(row, "maintenanceGoalId"),
		MaintenanceMessage: rowString(row, "maintenanceMessage"),
		PolicySnapshot:     policySnapshot,
		Qualification:      qualification,
		ID:                 bareID(rowString(row, "id")),
		OwnerUserID:        rowString(row, "ownerUserId"),
		AccountID:          bareID(rowString(row, "accountId")),
		PipelineID:         bareID(rowString(row, "pipelineId")),
		Repository:         normalizeRepository(rowString(row, "repository")),
		SHA:                strings.ToLower(rowString(row, "sha")),
		TreeHash:           rowString(row, "treeHash"),
		Mode:               pipelines.Mode(rowString(row, "mode")),
		Event:              pipelines.Event(rowString(row, "event")),
		RunKey:             rowString(row, "runKey"),
		Attempt:            rowInt(row, "attempt"),
		Trigger:            rowString(row, "trigger"),
		RerunOf:            bareID(rowString(row, "rerunOf")),
		RerunFailedOnly:    rowBool(row, "rerunFailedOnly"),
		DeliveryID:         rowString(row, "deliveryId"),
		InboundRequestID:   bareID(rowString(row, "inboundRequestId")),
		PullRequest:        rowInt(row, "pullRequest"),
		HeadBranch:         rowString(row, "headBranch"),
		ReleaseTag:         rowString(row, "releaseTag"),
		BaseSHA:            strings.ToLower(rowString(row, "baseSha")),
		Title:              rowString(row, "title"),
		Version:            rowString(row, "version"),
		Status:             rowString(row, "status"),
		Conclusion:         rowString(row, "conclusion"),
		RefusalCode:        rowString(row, "refusalCode"),
		RefusalMessage:     rowString(row, "refusalMessage"),
		RefusalScope:       rowString(row, "refusalScope"),
		FailureCode:        rowString(row, "failureCode"),
		FailureMessage:     rowString(row, "failureMessage"),
		CheckRunID:         rowID(row, "checkRunId"),
		CheckRunState:      rowString(row, "checkRunState"),
		WorkRunID:          rowString(row, "workRunId"),
		WorkGoalID:         bareID(rowString(row, "workGoalId")),
		DriverNodeID:       rowString(row, "driverNodeId"),
		DriverLeaseID:      rowString(row, "driverLeaseId"),
		DriverHeartbeatAt:  rowTime(row, "driverHeartbeatAt"),
		CancelRequested:    rowBool(row, "cancelRequested"),
		CancelledBy:        rowString(row, "cancelledBy"),
		QueuedAt:           rowTime(row, "queuedAt"),
		StartedAt:          rowTime(row, "startedAt"),
		FinishedAt:         rowTime(row, "finishedAt"),
		DurationMs:         rowInt64(row, "durationMs"),
		CreatedAt:          rowTime(row, "createdAt"),
	}
	for _, obj := range rowObjects(row, "notes") {
		r.Notes = append(r.Notes, Note{Code: rowString(obj, "code"), Message: rowString(obj, "message")})
	}
	for _, obj := range rowObjects(row, "stages") {
		r.Stages = append(r.Stages, StageSummary{
			Name:       rowString(obj, "name"),
			Status:     rowString(obj, "status"),
			DurationMs: rowInt64(obj, "durationMs"),
			Steps:      rowInt(obj, "steps"),
			Failed:     rowInt(obj, "failed"),
		})
	}
	return r
}

// channelFromRow reads a v1:pipelines:channel through pipelineChannelFull. The
// owner is kept as stored: it is what the driver borrows authority under.
func channelFromRow(row map[string]any) Channel {
	return Channel{
		ID:          bareID(rowString(row, "id")),
		OwnerUserID: rowString(row, "ownerUserId"),
		AccountID:   bareID(rowString(row, "accountId")),
		Name:        rowString(row, "name"),
		Kind:        rowString(row, "kind"),
		SecretRef:   rowString(row, "secretRef"),
		Status:      rowString(row, "status"),
		Recipients:  rowStrings(row, "recipients"),
	}
}

// outboundStatusFromRow reads a v1:platform:outboundRequest through
// outboundRequestFull, keeping only the delivery state: the notify stage
// staged the rest and does not read it back.
func outboundStatusFromRow(row map[string]any) OutboundStatus {
	return OutboundStatus{
		ID:        bareID(rowString(row, "id")),
		Status:    rowString(row, "status"),
		LastError: rowString(row, "lastError"),
		Attempts:  rowInt(row, "attempts"),
		SentAt:    rowTime(row, "sentAt"),
	}
}

// workStepFromRow reads a v1:work:step through workStepFull. The call is the
// driver's own declaration ({construct, name, stage, packages}); the result
// carries a skipped or cancelled step's reason; the receipt names the Library
// files the step's artifacts became; and the binding keeps the step's attempts,
// which a takeover continues from.
func workStepFromRow(row map[string]any) WorkStep {
	s := WorkStep{
		Key:             rowString(row, "key"),
		Seq:             rowInt(row, "seq"),
		Status:          rowString(row, "status"),
		Attempt:         rowInt(row, "attempt"),
		DurationMs:      rowInt64(row, "durationMs"),
		ErrorCode:       rowString(row, "errorCode"),
		ErrorMessage:    rowString(row, "errorMessage"),
		ArtifactFileIDs: rowStrings(row, "artifactFileIds"),
		Raw:             row,
	}
	if call, ok := row["call"].(map[string]any); ok {
		s.PipelineKind = pipelines.StepKind(rowString(call, "pipelineKind"))
		s.DefinitionFingerprint = rowString(call, "definitionFingerprint")
		s.VerificationFingerprint = rowString(call, "verificationFingerprint")
		s.TreeFingerprint = rowString(call, "treeFingerprint")
		s.EvidenceRunID = bareID(rowString(call, "evidenceRunId"))
		s.CarryFingerprint = rowString(call, "carryFingerprint")
		s.CarriedFrom = carriedFromCall(call["carriedFrom"])
		s.Stage = rowString(call, "stage")
		s.Name = rowString(call, "name")
		s.Packages = rowStrings(call, "packages")
		if skip, ok := call["skip"].(map[string]any); ok {
			s.Skip = &pipelines.Skip{Code: rowString(skip, "code"), Reason: rowString(skip, "reason")}
		}
	}
	if result, ok := row["result"].(map[string]any); ok {
		s.Result = result
		s.Reason = rowString(result, "reason")
	}
	if binding, ok := row["binding"].(map[string]any); ok {
		s.Binding = binding
	}
	return s
}

// inboundDeliveryFromRow reads a staged delivery through inboundRequestFull.
// The body and headers are taken as stored, untrimmed: the body is what the
// signature covered, byte for byte.
func inboundDeliveryFromRow(row map[string]any) InboundDelivery {
	body, _ := row["body"].(string)
	headers, _ := row["headersJson"].(string)
	return InboundDelivery{
		ID:                bareID(rowString(row, "id")),
		Source:            rowString(row, "source"),
		Body:              body,
		HeadersJSON:       headers,
		SignatureVerified: rowBool(row, "signatureVerified"),
	}
}

func packageFromRow(row map[string]any) PackageSource {
	return PackageSource{
		ID:           bareID(rowString(row, "id")),
		OwnerUserID:  rowString(row, "ownerUserId"),
		AccountID:    bareID(rowString(row, "accountId")),
		Name:         rowString(row, "name"),
		SourceKind:   rowString(row, "sourceKind"),
		RepoURL:      rowString(row, "repoUrl"),
		CredentialID: bareID(rowString(row, "credentialId")),
		Status:       rowString(row, "status"),
	}
}

func rowString(row map[string]any, key string) string {
	if row == nil {
		return ""
	}
	switch v := row[key].(type) {
	case string:
		return strings.TrimSpace(v)
	case json.Number:
		return v.String()
	}
	return ""
}

// rowInt64 reads a payload number. A float64 arm saturates (ClampFloat64ToInt64)
// rather than converting bare: an out-of-range conversion is
// implementation-defined, and a count read as a huge negative inverts every
// guard on it.
func rowInt64(row map[string]any, key string) int64 {
	if row == nil {
		return 0
	}
	switch v := row[key].(type) {
	case int:
		return int64(v)
	case int64:
		return v
	case float64:
		return num.ClampFloat64ToInt64(v)
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0
		}
		return n
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return 0
		}
		return n
	}
	return 0
}

// rowInt narrows rowInt64 to an int, saturating: every caller reads a
// count or an ordinal, where saturation is the answer that keeps order.
func rowInt(row map[string]any, key string) int { return num.ClampInt64(rowInt64(row, key)) }

// rowID reads a GitHub id the concepts store as text (installationId,
// checkRunId). Anything that is not a positive number is 0: no id.
func rowID(row map[string]any, key string) int64 {
	n := rowInt64(row, key)
	if n < 0 {
		return 0
	}
	return n
}

func rowBool(row map[string]any, key string) bool {
	if row == nil {
		return false
	}
	switch v := row[key].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true")
	}
	return false
}

func rowStrings(row map[string]any, key string) []string {
	if row == nil {
		return nil
	}
	var out []string
	switch v := row[key].(type) {
	case []string:
		for _, s := range v {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	}
	return out
}

func rowStringMap(row map[string]any, key string) map[string]string {
	if row == nil {
		return nil
	}
	out := map[string]string{}
	switch v := row[key].(type) {
	case map[string]string:
		for k, s := range v {
			out[k] = s
		}
	case map[string]any:
		for k, item := range v {
			if s, ok := item.(string); ok {
				out[k] = s
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func rowFloatMap(row map[string]any, key string) map[string]float64 {
	if row == nil {
		return nil
	}
	out := map[string]float64{}
	switch v := row[key].(type) {
	case map[string]float64:
		for k, f := range v {
			out[k] = f
		}
	case map[string]any:
		for k, item := range v {
			switch f := item.(type) {
			case float64:
				out[k] = f
			case int64:
				out[k] = float64(f)
			case int:
				out[k] = float64(f)
			case json.Number:
				if parsed, err := f.Float64(); err == nil {
					out[k] = parsed
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func rowObjects(row map[string]any, key string) []map[string]any {
	if row == nil {
		return nil
	}
	var out []map[string]any
	switch v := row[key].(type) {
	case []map[string]any:
		out = append(out, v...)
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	return out
}

// rowTime reads a datetime, the zero time for an absent or unreadable one.
func rowTime(row map[string]any, key string) time.Time {
	if row == nil {
		return time.Time{}
	}
	switch v := row[key].(type) {
	case time.Time:
		return v.UTC()
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return time.Time{}
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UTC()
			}
		}
	}
	return time.Time{}
}

// Every writer of the ownership row participates, including cancellation and
// re-staging. A caller's earlier witness must survive unchanged: refreshing it
// here would authorize a decision made before another replica's claim.
//
// The fence it sets from its own read also carries the account that row
// records (runWriteContext), for UpdateRun's borrow. A run that does not exist
// yet (a create) is fenced to stay absent and carries no account: CreateRun
// marks with the new row's own.
func (s *dslStore) fenceRunWrite(ctx context.Context, runID string) (context.Context, error) {
	if memql.HasRowVersionFence(ctx, RunConcept, runID) {
		return ctx, nil
	}
	run, err := s.RunByID(memql.ContextWithFreshRead(ctx), runID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return memql.ContextWithRowVersionFence(ctx, RunConcept, runID, time.Time{}), nil
	}
	return runWriteContext(ctx, *run), nil
}

// runAccountKey carries the account ONE run's row records, keyed by the run's
// bare id, from the read that fenced the run to UpdateRun's borrow: the fence
// is where the row was read, so its account rides beside it and no Store
// signature changes for it. Keyed per run, so a context fenced for one run never
// lends its account to a write of another, which then marks nothing and is
// judged as its owner.
type runAccountKey struct{ run string }

// runWriteContext is the fence a caller that holds the run row sets for the
// writes it decides on, plus the account that row records (runAccountKey). The
// row is the one it read fresh under the run's gate: a claim, every write under
// the lease (underLease), an undriven run's conclusion. With fenceRunWrite it
// is the only way this package fences a run, so no write of a run reaches
// UpdateRun's borrow without its account (TestThePipelinesBorrowIsOneFunction).
func runWriteContext(ctx context.Context, r Run) context.Context {
	ctx = memql.ContextWithRowVersionFence(ctx, RunConcept, r.ID, r.CreatedAt)
	return context.WithValue(ctx, runAccountKey{run: bareID(r.ID)}, bareID(r.AccountID))
}

// runAccountFor is the account the fence on ctx carries for runID, "" when it
// carries none: a run with no account, or a fence some caller set without it.
// "" marks nothing, so a write it reaches is judged as the run's owner.
func runAccountFor(ctx context.Context, runID string) string {
	account, _ := ctx.Value(runAccountKey{run: bareID(runID)}).(string)
	return account
}
