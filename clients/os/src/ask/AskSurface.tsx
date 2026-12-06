import { osScale } from "../system/scale";
import { askFailure, type AskAccess } from "./askFailure";
import { ProposeLesson } from "../apps/training/ProposeLesson";
import { AddButton } from "../kit/AddButton";
import { ContentSkeleton } from "../kit/ContentSkeleton";
import { Button } from "../kit";
import { Mark } from "../chrome/Mark";
import { AccountAvatar } from "../chrome/AccountAvatar";
import { AskLiveVoice } from "./AskLiveVoice";
import type { LiveVoiceSession } from "./liveVoiceSession";
import { useCallback, useEffect, useLayoutEffect, useRef, useState, useSyncExternalStore, type FormEvent } from "react";
import { ArrowUp, Mic, X, MessageCircle, MessagesSquare, Maximize2, Minimize2, Square, AudioLines, Paperclip } from "lucide-react";
import type { UploadProvider } from "../items/upload";
import { AskAttachmentChips, AskSentAttachments } from "./AskAttachments";
import { AskRoutingControls } from "./AskRoutingControls";
import { routeSupportsDestination } from "./askRoute";
import { useAskRoutes } from "./useAskRoutes";
import { useGrowingField } from "./useGrowingField";

import { conversationFeed } from "./conversationFeed";
import { ConversationSession, isConversationalWait, MAX_ASK_ATTACHMENTS, type AskRouteTarget, type AskTurn, type ConversationState } from "./conversationSession";
import { routeLabel } from "./routeLabels";
import { AskWait } from "./AskWait";
import { AskWorkLink } from "./AskWorkLink";
import { AskQuestion } from "./AskQuestion";
import { AskGoalPlanReviews } from "./AskGoalPlanReviews";
import { AskWorkQueue } from "./AskWorkQueue";
import { AskActivityLog } from "./AskActivityLog";
import { AskConversations } from "./AskConversations";
import { AskMessage } from "./AskMessage";
import { AskMessageRow } from "./AskMessageRow";
import { FileDownloadLink } from "../items/FileDownloadLink";
import type { AskTransport } from "./askController";
import { CHECKING_ASK, type AskAvailability } from "./useAskReadiness";
import { useReducedMotion, useVoice } from "./useVoice";
import type { VoicePorts, VoiceProblem, VoiceState } from "./voiceSession";
import { DEFAULT_ASK_SETTINGS, type AskSettings } from "../apps/settings/askSettings";

// THE Ask surface (spec C): one component behind all three entry points.
// Message field, streamed answer log, context chip. Errors render here in the
// surface's own voice -- never a toast.
//
// ===========================================================================
// THE MESSAGE FIELD IS ONE CONTROL (routes design, "Ask's message field")
// ===========================================================================
// One bordered frame: the files attached so far, then the text, two rows to
// start and growing upward to a share of the surface before it scrolls, then
// a control row that never moves -- Attach, Where, Route at the start; the
// microphones and Send at the end. The two menus are quiet text-and-chevron
// controls rather than boxed selects, so the frame reads as one thing.
//
// ===========================================================================
// VOICE (epic memql#4747)
// ===========================================================================
// The mic control's GEOMETRY does not change now that voice is real -- spec C
// promised that when it shipped the button inert, and it is the reason the
// level indicator is a ring ON the existing 30px circle rather than a meter
// beside it. It also puts voice in the shell's existing cue language: the
// arrival cue is "a box-shadow, never a background", and so is this.
//
// The level never enters React state. It moves at the frame rate, and putting
// it in state would re-render the streaming answer log sixty times a second
// to animate one ring; it is written to a CSS custom property on the button
// instead, from a rAF loop that only runs while the mic is live.


/** What the caption says, per phase. Exported so the tests read the copy. */
export const ASK_VOICE_HOLD = "Listening -- let go to send.";
export const ASK_VOICE_LATCHED = "Listening -- tap the mic when you are done.";
export const ASK_VOICE_HOLD_REVIEW = "Listening -- let go to put it in the box.";
export const ASK_VOICE_LATCHED_REVIEW = "Listening -- tap the mic to put it in the box.";
export const ASK_VOICE_FINISHING = "Finishing the transcript.";
/**
 * Rendered when this window was built with no voice wiring at all.
 *
 * The control stays PRESENT and disabled rather than disappearing: the row's
 * geometry is the same row every other window shows, and a control that is
 * missing in one place and present in another is a bug report. A disabled
 * control with no account of itself is the thing this shell does not do, so
 * the sentence stands under it rather than hiding in a tooltip.
 */
export const ASK_VOICE_UNAVAILABLE = "Voice is not wired up in this window. Typing works.";

/**
 * A refusal, in the surface's own voice: what happened, then what to do.
 *
 * `denied` covers both a person saying no and a Permissions-Policy that
 * forbids the page from asking -- the browser reports them identically -- so
 * the sentence names the browser rather than accusing the reader of a choice
 * they may not have made.
 */
export function voiceProblemSentence(problem: VoiceProblem): string {
  switch (problem.kind) {
    case "denied":
      return "The browser is blocking the microphone for this site. Allow it in the address bar, then press the mic again.";
    case "no-device":
      return "No microphone is connected.";
    case "device-busy":
      return "Another app is using the microphone. Close it and try again.";
    case "unsupported":
      return "This browser cannot record audio. Typing works.";
    default:
      // The server's own sentence names the fix -- "streaming transcription
      // is not configured" is what a cluster answers when no node is serving
      // it, and a friendlier paraphrase would drop the one fact that helps.
      return problem.message;
  }
}

export function AskSurface({
  transport,
  conversation: providedConversation,
  liveVoice,
  onOpenFile,
  onOpenWork,
  onOpenFleet,
  access,
  onClose,
  onToggleMaximize,
  maximized = false,
  voicePorts = null,
  settings = DEFAULT_ASK_SETTINGS,
  context = null,
  contextLabel,
  variant,
  autoFocus = false,
  availability = CHECKING_ASK,
  draft: providedDraft,
  onDraftChange,
  uploads = null,
  onManageRoutes,
}: {
  transport: AskTransport;
  conversation?: ConversationSession;
  liveVoice?: LiveVoiceSession;
  onClose?: () => void;
  onToggleMaximize?: () => void;
  maximized?: boolean;
  availability?: AskAvailability;
  onOpenFleet?: () => void;
  /** Who is asking, for recovery wording. Required: when it was optional an
   * absent value read as a person who can open Fleet, so a new call site that
   * forgot it would offer Fleet to people who cannot open it (design record
   * 2026-11-24-desktop-access, section 5). Both shell call sites pass
   * `useAskAccess()`. */
  access: AskAccess;
  draft?: string;
  onDraftChange?: (draft: string) => void;
  /** Absent = this window has no voice wiring; the control says so. */
  voicePorts?: VoicePorts | null;
  settings?: AskSettings;
  context?: string | null;
  contextLabel?: string;
  variant: "sheet" | "widget";
  autoFocus?: boolean;
  onOpenFile?: (fileId: string) => void;
  onOpenWork?: (runId?: string, conversationId?: string) => void;
  /** The shell's Library upload path; absent leaves the field with no Attach. */
  uploads?: UploadProvider | null;
  /** Opens Fleet, Routing, Routes: the route menu's last entry. */
  onManageRoutes?: () => void;
}) {
  const localConversation = useRef<ConversationSession | null>(null);
  if (!providedConversation && !localConversation.current) localConversation.current = new ConversationSession(transport);
  const conversation = providedConversation ?? localConversation.current!;
  const state = useSyncExternalStore(conversation.subscribe, conversation.getSnapshot);
  const error = state.error || state.snapshotError;
  const [panel, setPanel] = useState<"conversation" | "activity" | "conversations">("conversation");
  const showActivity = panel === "activity";
  const showConversations = panel === "conversations";
  const [activityTarget, setActivityTarget] = useState<{ turnId: string; messageKey: string } | null>(null);
  const restoreMessageFocus = useRef<string | null>(null);
  useEffect(() => {
    setPanel("conversation");
    setActivityTarget(null);
    restoreMessageFocus.current = null;
  }, [state.selectedId, state.discussion?.approval.id]);
  const conversationsRef = useRef<HTMLButtonElement | null>(null);
  const closePanel = useCallback(() => {
    setPanel("conversation");
    if (panel === "conversations") conversationsRef.current?.focus();
    else restoreMessageFocus.current = activityTarget?.messageKey ?? null;
  }, [panel, activityTarget]);
  const returnToComposer = useRef(false);
  useEffect(() => {
    if (panel === "conversation" && returnToComposer.current) {
      returnToComposer.current = false;
      inputRef.current?.focus();
    }
  });
  const draft = providedDraft ?? state.draft;
  const setDraft = onDraftChange ?? conversation.setDraft;
  const retryEdit = useRef(0);
  const draftRevision = useRef({ value: draft, revision: 0 });
  if (draftRevision.current.value !== draft) draftRevision.current = { value: draft, revision: draftRevision.current.revision + 1 };
  useEffect(() => () => { retryEdit.current++; }, [conversation]);
  const exchanges = state.turns;
  const originalTurns = new Map(exchanges.map(turn => [turn.id, turn]));
  const activityTurn = activityTarget ? originalTurns.get(activityTarget.turnId) : undefined;
  const busy = state.busy;
  const ready = availability.state === "ready";
  const nearBottom = useRef(true);
  const inputRef = useRef<HTMLTextAreaElement | null>(null);
  const surfaceRef = useRef<HTMLDivElement | null>(null);
  const fileRef = useRef<HTMLInputElement | null>(null);
  const logRef = useRef<HTMLDivElement | null>(null);
  const { routes, refresh: refreshRoutes } = useAskRoutes(transport);
  useGrowingField(inputRef, surfaceRef, draft);
  const attachments = state.attachments ?? [];
  const uploading = attachments.some(item => item.state === "uploading");
  const conversationScroll = useRef(0);
  useLayoutEffect(() => {
    const el = logRef.current;
    if (el) el.scrollTop = nearBottom.current ? el.scrollHeight : conversationScroll.current;
  }, [panel, maximized]);
  useLayoutEffect(() => {
    if (panel !== "conversation" || !restoreMessageFocus.current) return;
    const key = restoreMessageFocus.current;
    restoreMessageFocus.current = null;
    const button = [...(surfaceRef.current?.querySelectorAll<HTMLButtonElement>("[data-ask-message-menu]") ?? [])]
      .find(item => item.dataset.askMessageMenu === key);
    (button ?? inputRef.current)?.focus({ preventScroll: true });
  }, [panel]);
  const micRef = useRef<HTMLButtonElement | null>(null);
  const reducedMotion = useReducedMotion();

  const voice = useVoice(voicePorts, {
    onTranscript: (text) => setDraft(text),
    onActivity: conversation.recordDictation,
    onUtterance: (text) => {
      if (settings.commit === "send") {
        setDraft(send(text) ? "" : text);
      } else {
        setDraft(text);
        inputRef.current?.focus();
      }
    },
  });
  const controls = voice?.controls ?? null;
  useEffect(() => { if (state.voiceActive) controls?.cancel(); }, [state.voiceActive, controls]);
  const phase = voice?.state.phase ?? "idle";
  const live = phase === "listening" || phase === "transcribing";

  useEffect(() => {
    if (autoFocus) inputRef.current?.focus();
    return () => { if (!providedConversation) localConversation.current?.dispose(); };
  }, [autoFocus]);

  useEffect(() => {
    if (availability.state === "disconnected") {
      conversation.detach("Connection to the cluster was lost. Completed actions remain in Activity.");
    }
  }, [availability.state]);

  useEffect(() => {
    if (nearBottom.current) logRef.current?.scrollTo({ top: logRef.current.scrollHeight });
  }, [exchanges]);

  useEffect(() => {
    if (!state.focusQuestionId) return;
    if (panel !== "conversation") { setPanel("conversation"); return; }
    const question = Array.from(logRef.current?.querySelectorAll<HTMLElement>("[data-ask-question]") ?? [])
      .find(element => element.dataset.askQuestion === state.focusQuestionId);
    if (!question) return;
    nearBottom.current = false;
    const log = logRef.current!;
    // The rect difference is screen pixels; scrollTop is CSS pixels (system/scale.ts).
    const target = Math.max(0, log.scrollTop + (question.getBoundingClientRect().top - log.getBoundingClientRect().top) / osScale() - Math.max(0, (log.clientHeight - question.clientHeight) / 2));
    conversationScroll.current = target;
    log.scrollTo({ top: target });
    question.querySelector<HTMLTextAreaElement>("textarea")?.focus({ preventScroll: true });
    conversation.questionFocused();
  }, [state.focusQuestionId, panel, exchanges, conversation]);

  // The level ring. Runs only while the mic is live, writes only a CSS
  // variable. Reduced motion holds it at a readable constant rather than
  // dropping the cue: "no animation" would leave those readers with no way to
  // tell a live microphone from a dead one, which is a different failure from
  // the one the setting asks about.
  useEffect(() => {
    const el = micRef.current;
    if (!el || !controls) return;
    if (phase !== "listening") {
      el.style.setProperty("--os-mic-level", "0");
      return;
    }
    if (reducedMotion) {
      el.style.setProperty("--os-mic-level", "0.55");
      return;
    }
    let frame = 0;
    const tick = () => {
      el.style.setProperty("--os-mic-level", controls.level().toFixed(3));
      frame = requestAnimationFrame(tick);
    };
    frame = requestAnimationFrame(tick);
    return () => cancelAnimationFrame(frame);
  }, [phase, reducedMotion, controls]);

  // Esc unwinds one layer at a time: it stops a live utterance, and only a
  // second press closes the sheet. Capture phase so it runs before AskSheet's
  // own window listener, which would otherwise close the sheet out from under
  // a person who only meant to stop talking.
  useEffect(() => {
    if (!controls || !live) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.key !== "Escape") return;
      event.stopPropagation();
      controls.cancel();
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, [controls, live]);

  // Hold Space to talk -- SHEET ONLY. The sheet is a surface somebody
  // deliberately opened; the desk widget is always on screen, and Space on a
  // desktop must not start recording. The mic button's own Space still works
  // in both, because a focused button is an explicit target.
  useEffect(() => {
    if (!controls || variant !== "sheet" || !settings.spaceToTalk) return;
    const down = (event: KeyboardEvent) => {
      if (event.code !== "Space" || event.repeat) return;
      if (isTypingTarget(document.activeElement) || document.activeElement === micRef.current) return;
      event.preventDefault();
      controls.press();
    };
    const up = (event: KeyboardEvent) => {
      if (event.code !== "Space") return;
      if (document.activeElement === micRef.current) return;
      controls.release();
    };
    window.addEventListener("keydown", down);
    window.addEventListener("keyup", up);
    return () => {
      window.removeEventListener("keydown", down);
      window.removeEventListener("keyup", up);
    };
  }, [controls, variant, settings.spaceToTalk]);

  function send(prompt: string): boolean {
    if (!ready) return false;
    nearBottom.current = true;
    return conversation.send(prompt, context);
  }

  async function editFailedTurn(turn: AskTurn) {
    const edit = ++retryEdit.current;
    const revision = draftRevision.current.revision;
    if (turn.approvalId && !await conversation.prepareApprovalTurnRetry(turn.id)) return;
    if (edit !== retryEdit.current || revision !== draftRevision.current.revision) return;
    setDraft(turn.prompt);
    conversation.restoreAttachments(turn.attachments);
    inputRef.current?.focus();
  }

  function onSubmit(event: FormEvent) {
    event.preventDefault();
    // Send while the mic is live means "I am done", not "send the half of it
    // you have so far" -- otherwise the question goes and the microphone
    // stays open behind it.
    if (controls && live) {
      controls.commit();
      return;
    }
    const prompt = draft.trim();
    if (!prompt) return;
    if (send(prompt)) setDraft("");
  }

  const wired = voicePorts !== null;
  // Attach, Where and Route belong to an ordinary message. An approval
  // discussion carries no files and chooses no route.
  const plain = !state.discussion && !state.discussionDraft && !state.discussionOpening;
  const note = voiceNote(voice?.state, settings, wired);

  function openMessageActivity(turnId: string, messageKey: string) {
    controls?.cancel();
    setActivityTarget({ turnId, messageKey });
    setPanel("activity");
  }

  return (
    <div ref={surfaceRef} className="os-ask" data-os-ask={variant} onKeyDown={event => { if (event.key === "Escape" && panel !== "conversation") { event.stopPropagation(); closePanel(); } }}>
      <header className="os-window-bar os-ask-header">
        <div className="os-ask-heading"><strong>MemQL</strong><span>{contextLabel || "Ask"}</span></div>
        <div className="os-window-controls os-ask-actions"><div className="os-window-control-group">
          <AddButton label="New conversation" style={{ minWidth: 28, minHeight: 28 }} disabled={busy || state.loading || state.voiceActive} onClick={() => { void conversation.createConversation(); setPanel("conversation"); returnToComposer.current = true; }} />
          </div><div className="os-window-control-group">
          <button ref={conversationsRef} type="button" className="os-icon-button" title={showConversations ? "Conversation" : "Conversations"} aria-label={showConversations ? "Conversation" : "Conversations"} onClick={() => { if (showConversations) { closePanel(); return; } controls?.cancel(); setPanel("conversations"); }}>{showConversations ? <MessageCircle size={14} /> : <MessagesSquare size={14} />}</button>
          </div>{onClose || onToggleMaximize ? <div className="os-window-control-group">
          {onToggleMaximize ? <button type="button" className="os-icon-button" title={maximized ? "Restore Ask" : "Maximize Ask"} aria-label={maximized ? "Restore Ask" : "Maximize Ask"} onClick={onToggleMaximize}>{maximized ? <Minimize2 size={14} /> : <Maximize2 size={14} />}</button> : null}
          {onClose ? <button type="button" className="os-icon-button os-window-close" title="Close Ask" aria-label="Close Ask" onClick={onClose}><X size={14} /></button> : null}</div> : null}
        </div>
      </header>
      {state.discussionOpening ? <p className="os-ask-approval-context" role="status">Opening discussion.</p> : state.discussion && panel === "conversation" ? <section className="os-ask-approval-context" aria-label={state.discussion.approval.kind === "feedback" ? "Work feedback" : "Approval discussion"}>
        <div><strong>{state.discussion.approval.question || (state.discussion.approval.kind === "feedback" ? "Discuss this work" : "Discuss this approval")}</strong>{state.discussion.approval.summary && state.discussion.approval.summary !== state.discussion.approval.question ? <p>{state.discussion.approval.summary}</p> : null}{state.discussion.approval.kind !== "feedback" ? <p>Discussion and advice do not approve the blocked operation.</p> : null}</div>
        <button type="button" className="os-ask-retry" onClick={conversation.leaveDiscussion}>Return to conversation</button>
      </section> : state.discussionDraft && panel === "conversation" ? <section className="os-ask-approval-context" aria-label="Request discussion">
        <p>Reopen this request before sending a discussion message.</p>
        <button type="button" className="os-ask-retry" onClick={conversation.leaveDiscussion}>Return to conversation</button>
      </section> : null}
      {showActivity ? <div className="os-ask-content"><AskActivityLog message turns={activityTurn ? [activityTurn] : []} onClose={closePanel} onStop={busy && activityTurn?.state === "streaming" ? () => conversation.stop() : undefined} /></div> : showConversations ? <div className="os-ask-content"><AskConversations conversation={conversation} onOpen={changed => { if (changed) { nearBottom.current = true; conversationScroll.current = 0; } setPanel("conversation"); returnToComposer.current = true; }} /></div> : state.voiceActive && liveVoice ? <div className="os-ask-content"><AskLiveVoice session={liveVoice} /></div> : <div className="os-ask-content">
        <div className="os-ask-log" data-os-scroll-ignore ref={logRef} role="log" aria-label="Conversation" aria-live="polite" onScroll={() => { const el = logRef.current; if (el) { conversationScroll.current = el.scrollTop; nearBottom.current = el.scrollHeight - el.scrollTop - el.clientHeight < 72; } }}>
          {state.loading ? <ContentSkeleton kind="conversation" label="Opening conversation" /> : null}
          {exchanges.length === 0 && !state.loading ? <div className="os-ask-empty"><strong>What would you like to do?</strong><p>Ask a question, explore your workspace, or let MemQL help you get something done.</p></div> : null}
          {conversationFeed(exchanges).map(({ turn, completion, key, workState, responseAt, showAssistant }) => <div key={key} className="os-ask-exchange" data-state={turn.state}>
            {!completion ? <AskMessageRow messageKey={`${key}:user`} turn={originalTurns.get(turn.id)!} conversationId={state.selectedId} role="user" kind="request" text={turn.prompt} at={turn.startedAt} avatar={<AccountAvatar className="os-ask-avatar" />} onActivity={openMessageActivity}><div className="os-ask-byline"><strong>You</strong>{turn.routed?.targets?.length ? <span>Guidance</span> : null}<time dateTime={turn.startedAt}>{messageTime(turn.startedAt)}</time></div><p>{turn.prompt}</p><AskSentAttachments attachments={turn.attachments} onOpenFile={onOpenFile} />{turn.routed?.targets?.map((target, index) => <p key={`${target.runId}:${index}`} className="os-caption os-ask-route-label">{`To ${targetTitle(target, exchanges)} · ${routeLabel(target.status)}`}</p>)}{turn.routed?.targets?.some(target => !target.approvalId) && state.selectedId ? <ProposeLesson conversationId={state.selectedId} turnId={turn.id} text={turn.prompt} /> : null}{turn.approvalId && state.discussion?.approval.id !== turn.approvalId ? <button type="button" className="os-ask-retry" onClick={() => { void conversation.discussApproval(turn.approvalId!); }}>View request</button> : null}</AskMessageRow> : null}
            {showAssistant ? <AskMessageRow messageKey={`${key}:assistant`} turn={originalTurns.get(turn.id)!} conversationId={state.selectedId} role="assistant" kind={!completion && turn.acknowledgement ? "acknowledgement" : "response"} text={[!completion ? routeReply(turn) : "", turn.answer, !completion ? turn.question?.text : "", turn.error ? askErrorSummary(turn.error, access) : ""].filter(Boolean).join("\n\n")} at={responseAt} avatar={<span className="os-avatar os-ask-avatar os-ask-avatar-memql" aria-hidden><Mark size={22} /></span>} onActivity={openMessageActivity}><div className="os-ask-byline"><strong>{turn.advisor ? "Another agent" : "MemQL"}</strong>{turn.approvalId ? <span>Advice</span> : null}{responseAt ? <time dateTime={responseAt} title={new Date(responseAt).toLocaleString()}>{messageTime(responseAt)}</time> : null}</div>
              {completion ? <p className="os-ask-result-context">{turn.workTitle || turn.prompt}</p> : routeReply(turn) ? <p className="os-ask-route-reply">{routeReply(turn)}</p> : null}
              {turn.answer ? <AskMessage text={turn.answer} trailing={!turn.approvalId && (!completion || !turn.acknowledgement) && !isConversationalWait(turn) && (turn.background || turn.acknowledgement || turn.state === "queued" || turn.state === "waiting") && turn.runId && onOpenWork ? <AskWorkLink title={turn.workTitle || turn.prompt} state={workState} onOpen={() => onOpenWork(turn.runId, state.selectedId ?? undefined)} /> : undefined} /> : null}
              {turn.question && !completion ? <AskQuestion key={turn.question.id} question={turn.question} onAnswer={answer => conversation.answerQuestion(turn.question!, answer)} /> : null}
              {turn.activity.filter(event => event.kind === "artifact" && event.phase === "completed" && typeof event.arguments?.fileId === "string").map(event => <span key={event.id} className="os-ask-file-actions"><FileDownloadLink fileId={event.arguments!.fileId as string} name={event.name || "file"} />{onOpenFile ? <> · <button type="button" className="os-ask-retry" onClick={() => onOpenFile(event.arguments!.fileId as string)}>Open in Files</button></> : null}</span>)}
              {turn.state === "streaming" || isConversationalWait(turn) ? <AskWait activity={turn.activity} startedAt={turn.startedAt} hasText={Boolean(turn.answer)} /> : null}
              {turn.error ? <div className="os-ask-error"><p role="alert">{askErrorSummary(turn.error, access)}</p>{askErrorSummary(turn.error, access) !== turn.error ? <details><summary>Details</summary><p>{turn.error}</p></details> : null}{!busy ? <button type="button" className="os-ask-retry" onClick={() => { void editFailedTurn(turn); }}>{turn.approvalId && turn.advisor ? "Edit and ask another agent" : "Edit and try again"}</button> : null}{onOpenFleet && askFailure(turn.error, access).fleet ? <button type="button" className="os-ask-retry" onClick={onOpenFleet}>Open Fleet</button> : null}</div> : null}
            </AskMessageRow> : null}
          </div>)}
          <AskGoalPlanReviews key={state.selectedId} turns={exchanges} discussionRunId={state.discussion?.approval.runId} />
        </div>
      </div>
      }
      {error ? <p className="os-ask-error" role="alert">{askErrorSummary(error, access)}</p> : null}
      {state.guidanceNotice ? <p className="os-ask-guidance-notice" role="status">{state.guidanceNotice}</p> : null}
      {liveVoice && !state.voiceActive ? <AskLiveVoice session={liveVoice} errorsOnly /> : null}
      {!state.voiceActive && panel === "conversation" ? <AskWorkQueue turns={exchanges.filter(turn => !turn.approvalId)} onOpen={onOpenWork ? runId => onOpenWork(runId, state.selectedId ?? undefined) : undefined} deciding={state.stopDecisions} onDecideStop={transport.decideStop ? (turnId, runId, decision) => { void conversation.decideStop(turnId, runId, decision); } : undefined} /> : null}
      {state.discussion && !state.voiceActive && panel === "conversation" ? <div className="os-ask-discussion-actions">
        <span className="os-caption" role="status">{approvalDiscussionStatus(state, exchanges)}</span>
        <div>{state.discussionRetry && !state.discussionSending && !state.guidanceSending ? <Button tone="quiet" onClick={() => conversation.retryDiscussion()}>{state.discussionRetry.advisor ? "Retry investigation" : "Retry message"}</Button> : null}
        {!state.discussionDraft?.advisor && !state.discussionRetry && state.discussion.canAskAdvisor && !state.discussionSending && !state.guidanceSending ? <Button tone="quiet" onClick={() => conversation.sendDiscussion(draft.trim() || "Investigate why this work is blocked and suggest a safe next step.", true)}>Ask another agent</Button> : null}
        {state.guidanceRetry && !state.discussionSending ? <Button tone="quiet" busy={state.guidanceSending} onClick={() => { void conversation.retryGuidance(); }}>Retry continuing</Button> : null}
        {!state.guidanceRetry && state.discussion.canSendGuidance && draft.trim() && Array.from(draft.trim()).length <= 4000 && !state.discussionSending ? <Button tone="quiet" busy={state.guidanceSending} onClick={() => { void conversation.sendGuidance(); }}>Send guidance</Button> : null}</div>
        {state.discussion.canSendGuidance && Array.from(draft.trim()).length > 4000 ? <span className="os-caption">Keep guidance to 4,000 characters or fewer.</span> : null}
      </div> : null}
      {!state.voiceActive && panel === "conversation" ? <form className="os-ask-input" onSubmit={onSubmit}>
        {plain ? <AskAttachmentChips attachments={attachments} onRemove={conversation.removeAttachment} /> : null}
        <textarea
          rows={2}
          onKeyDown={event => { if (event.key === "Enter" && !event.shiftKey && !event.nativeEvent.isComposing) { event.preventDefault(); if (draft.trim() && send(draft)) setDraft(""); } }}
          ref={inputRef}
          className="os-ask-field"
          placeholder={live ? "Listening" : state.discussion || state.discussionDraft ? "Discuss this request or write guidance" : "Ask"}
          aria-label="Ask"
          value={draft}
          // Read-only, never disabled, and only while the mic is writing it:
          // the next delta carries the WHOLE transcript, so a character typed
          // here would vanish on the following word. It stays focusable and
          // selectable, and it comes straight back the moment voice ends.
          readOnly={live}
          onChange={(event) => setDraft(event.target.value)}
        />
        <div className="os-ask-controls">
          <div className="os-ask-controls-start">
            {plain && uploads ? <>
              <button type="button" className="os-ask-tool" aria-label="Attach files" title="Attach files" disabled={attachments.length >= MAX_ASK_ATTACHMENTS} onClick={() => fileRef.current?.click()}><Paperclip size={15} aria-hidden /></button>
              <input ref={fileRef} type="file" multiple hidden tabIndex={-1} aria-hidden onChange={event => { const files = Array.from(event.target.files ?? []); event.target.value = ""; if (files.length > 0) conversation.attach(files, uploads); }} />
            </> : null}
            {plain ? <AskRoutingControls route={state.route} destination={state.destination} routes={routes} onOpen={refreshRoutes} onManage={onManageRoutes} onRoute={conversation.setRoute} onDestination={conversation.setDestination} /> : null}
          </div>
          <div className="os-ask-controls-end">
            <button
            ref={micRef}
            type="button"
            className="os-ask-mic"
            data-voice={phase}
            title={live ? "Stop dictation" : "Dictate a message"}
            aria-label={live ? "Stop listening" : "Dictate a message"}
            aria-pressed={live}
            disabled={!wired}
            onPointerDown={(event) => {
              if (!controls) return;
              event.preventDefault();
              try {
                event.currentTarget.setPointerCapture(event.pointerId);
              } catch {
                // jsdom and some touch stacks have no capture; the gesture
                // still works, it just does not survive leaving the button.
              }
              controls.clearProblem();
              controls.press();
            }}
            onPointerUp={(event) => {
              if (!controls) return;
              try {
                event.currentTarget.releasePointerCapture(event.pointerId);
              } catch {
                /* see above */
              }
              controls.release();
            }}
            // CANCEL, NOT RELEASE. `pointercancel` means the browser took the
            // gesture over -- on touch, that is a finger sliding off the mic
            // into a scroll. Treating it as a release would LATCH, leaving a
            // hot microphone behind a gesture the person abandoned; cancelling
            // closes the device and sends nothing, which is the reading that
            // asserts least about what they meant.
            onPointerCancel={() => controls?.cancel()}
            onKeyDown={(event) => {
              if (!controls || (event.key !== " " && event.key !== "Enter")) return;
              // preventDefault suppresses the synthetic click a button fires on
              // Space, which would otherwise press the mic a second time.
              event.preventDefault();
              if (!event.repeat) {
                controls.clearProblem();
                controls.press();
              }
            }}
            onKeyUp={(event) => {
              if (!controls || (event.key !== " " && event.key !== "Enter")) return;
              event.preventDefault();
              controls.release();
            }}
          >
            <Mic size={15} aria-hidden />
          </button>
            {liveVoice && !state.discussion && !state.discussionOpening && !state.discussionDraft ? <button type="button" className="os-ask-mic" title="Talk with MemQL" aria-label="Talk with MemQL" disabled={!ready || busy || live} onClick={() => { controls?.cancel(); void liveVoice.start(context, settings.voice ?? "female"); }}><AudioLines size={17} /></button> : null}
            {/* SEND IS ABSENT WHILE THERE IS NOTHING TO SEND, and its slot
                stays, so the microphones beside it do not move as typing
                starts. While a turn runs it is Stop. */}
            <span className="os-ask-send-slot">{busy ? <button type="button" className="os-ask-send" aria-label="Stop reply" title="Stop this work" onClick={() => conversation.stop()}><Square size={13} /></button> : live || draft.trim() ? <button
          type="submit"
          className="os-ask-send"
          aria-label={live ? "Finish" : state.discussionDraft?.advisor ? "Ask another agent" : state.discussion || state.discussionDraft ? "Send discussion message" : "Send"}
          disabled={!live && (!ready || busy || state.discussionOpening || state.discussionSending || state.guidanceSending || (!!state.discussionDraft && state.discussionDraft.approvalId !== state.discussion?.approval.id) || (state.discussion && (!state.discussion.canAskAdvisor || !!state.discussionRetry)) || (plain && !routeSupportsDestination(state.route, state.destination)) || uploading || !draft.trim())}
        >
          <ArrowUp size={15} aria-hidden />
        </button> : null}</span>
          </div>
        </div>
      </form> : null}
      {phase === "transcribing" && !state.voiceActive && panel === "conversation" ? <AskWait activity={state.dictationActivity} startedAt={state.dictationActivity.at(-1)?.at ?? new Date().toISOString()} hasText={false} label="Transcribing" /> : null}
      {note && phase !== "transcribing" && !state.voiceActive && panel === "conversation" ? (
        <p
          className="os-caption os-ask-micnote"
          data-note={!wired || voice?.state.problem ? "problem" : "state"}
        >
          {note}
        </p>
      ) : null}
    </div>
  );
}

/** The one sentence under the input, or null when there is nothing to say. */
export function voiceNote(
  state: VoiceState | undefined,
  settings: AskSettings,
  wired: boolean,
): string | null {
  if (!wired) return ASK_VOICE_UNAVAILABLE;
  if (!state) return null;
  if (state.problem) return voiceProblemSentence(state.problem);
  if (state.phase === "transcribing") return ASK_VOICE_FINISHING;
  if (state.phase === "listening") {
    if (settings.commit === "review") {
      return state.latched ? ASK_VOICE_LATCHED_REVIEW : ASK_VOICE_HOLD_REVIEW;
    }
    return state.latched ? ASK_VOICE_LATCHED : ASK_VOICE_HOLD;
  }
  // `starting` says nothing on purpose. With permission already granted it
  // lasts a few milliseconds, and a caption that appears and vanishes reads
  // as a glitch; with permission not yet granted, the browser's own prompt is
  // on screen saying it better than this line could.
  return null;
}

function isTypingTarget(el: Element | null): boolean {
  if (!(el instanceof HTMLElement)) return false;
  return el.tagName === "INPUT" || el.tagName === "TEXTAREA" || el.isContentEditable;
}

/** A goal a message went to, named as its card names it when no title was recorded. */
function targetTitle(target: AskRouteTarget, turns: readonly AskTurn[]): string {
  const title = (target.title ?? "").trim();
  if (title) return title;
  const work = turns.find(turn => turn.runId && turn.runId === target.runId);
  return work?.workTitle || work?.prompt || "this work";
}

/** A split message's reply, said before its new request's own answer. A message
 *  that opened no goal of its own already has the reply as its answer. */
function routeReply(turn: AskTurn): string {
  const reply = turn.routed?.reply?.trim() ?? "";
  return reply !== turn.answer.trim() ? reply : "";
}

/** Keep diagnostic context available without making the conversation a log viewer. */
function askErrorSummary(message: string, access?: AskAccess): string {
  return askFailure(message, access).summary;
}

function approvalDiscussionStatus(state: ConversationState, exchanges: AskTurn[]): string {
  const discussion = state.discussion!;
  if (state.discussionSending) return "Sending discussion message.";
  if (state.discussionRetry) return "Retry resends your original message. Your new text stays in the composer.";
  if (state.guidanceRetry) return "Retry continuing resends your saved guidance. Your new message stays in the composer.";
  if (exchanges.some(turn => turn.approvalId === discussion.approval.id && ["queued", "waiting", "streaming"].includes(turn.state))) return "Advice is being prepared. You can keep writing.";
  if (discussion.canSendGuidance) {
    if (!discussion.canAskAdvisor) return "Send guidance to the waiting work. This does not grant access.";
    return "Send a message to discuss, or send your guidance to the waiting work.";
  }
  return discussion.canAskAdvisor ? "Send a message to discuss this request." : "This request is no longer waiting. Return to conversation to continue.";
}

function messageTime(value: string): string { const date = new Date(value); return Number.isFinite(date.valueOf()) ? date.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" }) : ""; }
