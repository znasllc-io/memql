import { ContentSkeleton } from "../kit/ContentSkeleton";
import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import { Fingerprint } from "lucide-react";
import { useAuth } from "./AuthProvider";
import { nativeIdentity, oauthFields, value, IdentityRequestError, type IdentityPage } from "./nativeIdentity";
import { Wizard } from "../kit/Wizard";
import { OWNERSHIP_STEP_SUBTITLES, OwnershipWizard } from "./OwnershipWizard";
import { EntryLayout } from "../kit/EntryLayout";
import { EntryPending, useEntryTransition } from "../kit/EntryPending";
import { deviceAuthenticatorName, loginWithPasskey, onlySecurityKeys, passkeyWindowRemembered, registerPasskey, type PasskeyPlace } from "./passkeys";
import { Field, Button, Head } from "../kit/controls";
import { IdentityAccount } from "../apps/identity/IdentityAccount";
import { SignInPage, signInProblem, type SignInProblem } from "./SignInPage";
import { IdentityFrame } from "./IdentityFrame";
import { DeviceApproval, deviceTitle } from "./DeviceApproval";
import { Mark } from "../chrome/Mark";
import ReactMarkdown from "react-markdown";

// The local ownership wizard's one sentence, the same on both of its pages:
// the stage below it changes from the email to the passkey, the wizard does not.
const LOCAL_OWNER_LEAD = "The passkey is how the owner signs in to this local installation. No email is used.";

export function IdentityScreen({ initialPath, embedded = false }: { initialPath: string; embedded?: boolean }) {
  const { config, authSource, status, completeSignIn } = useAuth();
  const [page, setPage] = useState<IdentityPage>();
  const [path, setPath] = useState(initialPath);
  const [busy, setBusy] = useState(true);
  const [leaving, setLeaving] = useState(false);
  const [error, setError] = useState("");
  const [pagingError, setPagingError] = useState("");
  const [refreshNeeded, setRefreshNeeded] = useState(false);
  const [loginProblem, setLoginProblem] = useState<SignInProblem>();
  const [passkeyPending, setPasskeyPending] = useState(false);
  const actionPending = useRef(false);
  const [fields, setFields] = useState<Record<string, string>>({});
  const csrf = useRef("");
  const generation = useRef(0);

  const load = useCallback(async (next: string, form?: Record<string, string>) => {
    const revision = ++generation.current;
    const target = new URL(next, window.location.origin);
    const appendTokens = form === undefined && target.pathname === "/me/tokens" && !!target.searchParams.get("cursor");
    setBusy(true); setError(""); setPagingError(""); setRefreshNeeded(false); setLoginProblem(undefined);
    try {
      const bearer = status === "signed-in" ? await authSource.bearer() : null;
      let result = await nativeIdentity(config, next, { form, csrf: csrf.current, bearer: bearer || undefined });
      for (let hop = 0; result.redirect && hop < 8; hop++) {
        const target = new URL(result.redirect, config.identityUrl);
        if (target.origin !== new URL(config.identityUrl).origin) {
          // A redirect is emitted only by identity after its OAuth validation.
          if (revision !== generation.current) return;
          setLeaving(true);
          await completeSignIn(target.toString()); return;
        }
        next = target.pathname + target.search;
        result = await nativeIdentity(config, next, { bearer: bearer || undefined });
      }
      if (revision !== generation.current) return;
      if (result.redirect || !result.page) throw new Error("Identity could not open this page");
      if (appendTokens && result.page !== "me/tokens") throw new Error(value(result.data || {}, "Message") || "The token page could not be read.");
      csrf.current = result.csrf || csrf.current;
      if (form && result.page === "error") throw new Error(value(result.data || {}, "Message") || "Identity could not complete this request");
      setPath(next); setPage(previous => {
        if (!appendTokens || previous?.page !== "me/tokens") return result;
        const older = Array.isArray(previous.data?.Tokens) ? previous.data.Tokens : [];
        const incoming = Array.isArray(result.data?.Tokens) ? result.data.Tokens : [];
        // Same-session cursor pages append by token identity. A normal read
        // or write still replaces the answer. Keep a newly issued one-time
        // token visible while paging; never persist it outside this view.
        const tokens = [...new Map([...older, ...incoming].map(row => [value(row, "ID"), row])).values()];
        return { ...result, data: { ...previous.data, ...result.data, Tokens: tokens,
          NewToken: result.data?.NewToken || previous.data?.NewToken } };
      });
      setFields({ email: value(result.data || {}, "PrefillEmail"), user_code: value(result.data || {}, "PrefillCode") });
    } catch (err) {
      if (revision === generation.current) {
        setLeaving(false);
        const sentence = err instanceof Error ? err.message : "Identity is unavailable";
        if (appendTokens) setPagingError(sentence); else setError(sentence);
        setRefreshNeeded(err instanceof IdentityRequestError && err.code === "csrf_expired");
      }
    } finally { if (revision === generation.current) setBusy(false); }
  }, [config, authSource, status, completeSignIn]);

  useEffect(() => { void load(initialPath); return () => { generation.current++; }; }, [initialPath, load]);
  // Asked only where a passkey is created. A browser that can keep it only on
  // a security key leaves someone without one stuck at its prompt otherwise.
  const [securityKeyOnly, setSecurityKeyOnly] = useState(false);
  useEffect(() => {
    if (page?.page !== "setup_passkey") return;
    let live = true;
    void onlySecurityKeys().then(only => { if (live) setSecurityKeyOnly(only); });
    return () => { live = false; };
  }, [page?.page]);
  const data = page?.data || {};
  const submit = (next: string, form: Record<string, string>) => { if (!busy) void load(next, form); };
  // ONE PRESS FROM THE WIZARD TO THE PROMPT. "Create passkey" on the local
  // wizard's last step claims the cluster, and the passkey page that comes
  // back opens this device's prompt by itself instead of asking for a second
  // press of the same thing. If the browser will not open it without a fresh
  // press (or the person cancels), the page's own button is still there.
  const autoPasskey = useRef(false);
  const run = async (action: () => Promise<void>, signingIn = false) => {
    if (actionPending.current || busy) return;
    actionPending.current = true;
    setBusy(true); setError(""); setRefreshNeeded(false); setLoginProblem(undefined); setPasskeyPending(signingIn);
    try { await action(); } catch (err) {
      setLeaving(false);
      if (signingIn) setLoginProblem(signInProblem(err));
      else setError(err instanceof Error ? err.message : "Identity operation failed");
    } finally { actionPending.current = false; setBusy(false); setPasskeyPending(false); }
  };
  // The owner's passkey for a cluster being claimed, created on this device
  // unless the person asked for another one.
  const completeOwnerPasskey = (place?: PasskeyPlace) => void run(async () => {
    try {
      const destination = await registerPasskey(config, `Bootstrap ${value(page?.data || {}, "EnrollmentToken")}`, "Owner passkey", place);
      if (!destination) throw new Error("Setup is still incomplete. Retry this step.");
      window.location.assign(destination);
    } catch (err) {
      // A cancelled or refused prompt is the person's answer, not a fault.
      if (err instanceof DOMException && err.name === "NotAllowedError") throw new Error("No passkey was created. Try again when you are ready.");
      throw err;
    }
  });
  useEffect(() => {
    if (page?.page !== "setup_passkey" || busy || !autoPasskey.current) return;
    autoPasskey.current = false;
    // A passkey window opens only from a press, so it waits for the button.
    if (typeof PublicKeyCredential === "undefined" || passkeyWindowRemembered()) return;
    completeOwnerPasskey();
    // Once per arrival from the wizard's press; completeOwnerPasskey is
    // rebuilt every render and must not re-arm it.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [page?.page, busy]);
  const field = (name: string, label: string, type = "text") => <Field label={label}><input className="os-input" aria-label={label}
    type={type} value={fields[name] || ""} onChange={e => setFields(f => ({ ...f, [name]: e.target.value }))} /></Field>;
  const act = (label: string, onClick: () => void) => <Button tone="primary" disabled={busy} onClick={onClick}>{label}</Button>;

  // Poll only for the lifetime reported by identity; an outage is an error,
  // never evidence that an email was approved or ownership was acquired.
  useEffect(() => {
    const request = value(page?.data || {}, "RequestId");
    if (page?.page !== "check_email" || !request) return;
    const deadline = Date.now() + Number(page.data?.PollSeconds || 0) * 1000;
    let stopped = false;
    let timer: ReturnType<typeof setTimeout>;
    const poll = async () => {
      if (stopped) return;
      if (Date.now() >= deadline) { setError("This sign-in link has expired. Request a new link."); return; }
      try {
        const response = await nativeIdentity(config, `/auth/magic-link/status?request=${encodeURIComponent(request)}`);
        if (stopped) return;
        const state = response.state as string;
        if (state === "approved") { void load("/auth/magic-link/finish", { request }); return; }
        if (state === "consumed") { window.location.assign("/"); return; }
        if (state === "expired") { setError("This sign-in link has expired."); return; }
        timer = setTimeout(poll, 2000);
      } catch { if (!stopped) setError("Verification status is unavailable. Retry when the connection returns."); }
    };
    timer = setTimeout(poll, 2000);
    return () => { stopped = true; clearTimeout(timer); };
  }, [page, config, load]);

  const entryTransition = useEntryTransition(leaving || (!page && busy && !embedded));
  if (entryTransition.show) return <EntryPending label={leaving ? "Completing sign-in" : "Opening identity"} leaving={entryTransition.leaving} />;

  if (page?.page === "setup_wizard") return <EntryLayout><OwnershipWizard data={data} busy={busy} error={error} submit={(next, form) => {
    if (next === "/setup" && data.Local === true) autoPasskey.current = true;
    submit(next, form);
  }} /></EntryLayout>;

  // A LOCAL installation names its owner at install time, so its first owner
  // step is the last stop of the ownership wizard, not a separate card: the
  // email is confirmed in the same surface that then creates the passkey.
  if (page?.page === "setup_resume" && data.Local === true && data.HasProof !== true) {
    const steps = ["Organization and owner", "Your installation", "Joining the cluster", "Register passkey"];
    const valid = /^[^\s@]+@[^\s@]+$/.test((fields.email || "").trim());
    const proceed = () => { if (valid) { autoPasskey.current = true; submit("/auth/setup/resume", { ...oauthFields(data), ...fields }); } };
    return <EntryLayout><Wizard leadingIcon={<Mark />} icon={<Fingerprint />} title="Register owner passkey"
      lead={LOCAL_OWNER_LEAD}
      label="Ownership setup" open="passkey" onOpen={() => {}}
      steps={steps.map((name, i) => ({ id: i === steps.length - 1 ? "passkey" : String(i), name, sentence: OWNERSHIP_STEP_SUBTITLES[name], state: i === steps.length - 1 ? "open" : "done",
        body: i === steps.length - 1 ? <form className="os-identity-fields" onSubmit={event => { event.preventDefault(); if (!busy) proceed(); }}><p>Confirm the owner email used during installation.</p>{field("email", "Owner email", "email")}</form> : undefined }))}
      notices={error ? <p role="alert">{error}</p> : undefined}
      status={{ word: busy ? "Checking the owner email" : valid ? "Your turn" : "Enter the owner email", tone: busy ? "busy" : "none" }}
      acts={busy || !valid ? [] : [{ label: "Create passkey", tone: "primary", onAct: proceed }]} /></EntryLayout>;
  }

  if (page?.page === "setup_passkey") {
    const steps = ["Organization and owner", "Your installation", "Joining the cluster", ...(data.Local === true ? [] : ["Verify email"]), "Register passkey"];
    const authenticator = deviceAuthenticatorName();
    const complete = completeOwnerPasskey;
    return <EntryLayout><Wizard leadingIcon={<Mark />} icon={<Fingerprint />} title={data.Local === true ? "Register owner passkey" : "Finish ownership setup"}
      lead={data.Local === true ? LOCAL_OWNER_LEAD : "Email verified. Register a passkey before you can enter MemQL OS."}
      label="Ownership setup" open="passkey" onOpen={() => {}}
      steps={steps.map((name, i) => ({ id: i === steps.length - 1 ? "passkey" : String(i), name, sentence: OWNERSHIP_STEP_SUBTITLES[name], state: i === steps.length - 1 ? "open" : "done", body: <>
        <p>{securityKeyOnly
          ? "This browser can save a passkey only to a security key. Without one, use Chrome, which can save it to your Google account or your phone."
          : authenticator ? `Create your passkey with ${authenticator}.` : "Your browser will ask you to confirm the passkey."}</p></> }))}
      notices={error ? <p role="alert">{error}</p> : undefined}
      status={{ word: busy ? "Waiting for your passkey" : "Passkey required", tone: busy ? "busy" : "none" }}
      acts={busy ? [] : [
        ...(error ? [{ label: "Reload setup", text: true, onAct: () => window.location.assign("/") }] : []),
        ...(securityKeyOnly || data.HasProof ? [] : [{ label: "Use another device", text: true, onAct: () => complete("other") }]),
        { label: passkeyWindowRemembered() ? "Open window" : data.HasProof ? "Finish setup" : "Create passkey", tone: "primary", onAct: () => complete() },
      ]} /></EntryLayout>;
  }

  if (page?.page === "login") return <SignInPage data={data} clientId={config.oauthClientId} fields={fields}
    busy={busy} passkeyPending={passkeyPending} problem={loginProblem ?? (error ? signInProblem(error) : undefined)}
    onField={(name, text) => setFields(held => ({ ...held, [name]: text }))}
    onSubmit={() => submit("/login", { ...oauthFields(data), ...fields, form: data.Stage === "waitlist_signup" ? "waitlist" : data.Stage === "needs_invite" ? "invite" : "email" })}
    onPasskey={() => void run(async () => {
      const destination = await loginWithPasskey(config, oauthFields(data));
      // A protected identity entry (such as a device request) remains the
      // destination after first-party sign-in; do not lose it at the OS home.
      if (!value(data, "ClientID") && initialPath !== "/login" && initialPath !== "/authorize") window.location.reload();
      else { setLeaving(true); await completeSignIn(destination); }
    }, true)}
    onLegal={next => void load(next)}
    onSetup={() => void load(`/setup?${new URLSearchParams(oauthFields(data))}`)} />;

  let title = data.Layout?.Title || "Identity";
  let body: ReactNode;
  switch (page?.page) {
    case "setup_resume":
      title = "Resume ownership setup";
      body = <><p>Ownership setup has started but is not complete.</p>
        {data.HasProof === true && act("Resume with your passkey", () => void run(async () => window.location.assign(await loginWithPasskey(config, oauthFields(data)))))}
        {(data.Local !== true || data.HasProof !== true) && <form className="os-signin-form" onSubmit={event => { event.preventDefault(); if (!busy) submit("/auth/setup/resume", { ...oauthFields(data), ...fields }); }}>
          <p>{data.Local === true ? "Enter the owner email used during installation to register your first passkey. No email will be sent." : "Enter the owner email used during installation. Open the verification link in your email before registering a passkey."}</p>
          {field("email", "Owner email", "email")}
          <Button type="submit" tone="primary" disabled={busy} busy={busy}>{data.Local === true ? "Continue to passkey" : "Send verification link"}</Button>
        </form>}
        {data.Local === true && data.HasProof === true && <p>Your passkey was already created. Use it to finish setup.</p>}</>;
      break;
    case "check_email":
      title = data.Action === "access_request_created" ? "Request received" : "Check your email";
      body = <><p>{data.Action === "access_request_created" ? "Your access request has been received. An administrator will follow up at" : "Open the verification link sent to"} <strong>{value(data, "Email")}</strong>.</p>
        {data.Action !== "access_request_created" && <p>Return to this browser to continue. The link expires in {value(data, "ExpiresIn")}.</p>}
        {data.Action !== "access_request_created" && data.SharedMailboxHint === true && <p>Anyone who can read this shared mailbox can use its sign-in links. A passkey can keep access personal.</p>}
        {data.Action !== "access_request_created" && act("Check again", () => void load(path))}</>; break;
    case "landing":
      title = value(data, "Problem") || (data.Approved ? "Sign-in confirmed" : "Confirm sign-in");
      body = <><p>{value(data, "Message") || `Sign in as ${value(data, "MaskedEmail")}.`}</p>
        {data.Approved === true ? <p>Return to the device where you requested the link.</p> : !data.Problem && act("Continue", () => submit("/auth/landing", { ml: value(data, "MagicToken") }))}</>; break;
    case "enroll":
      title = value(data, "Heading") || value(data, "LiveHeading") || "Set up your passkey";
      body = <><p>{value(data, "Message") || `Add a passkey for ${value(data, "AccountLabel")}.`}</p><p>{value(data, "NextStep") || value(data, "SingleUseNote")}</p>
        {!data.Rejection && <>{field("label", "Passkey name")}{act("Add passkey", () => void run(async () => {
          const code = new URL(path, config.identityUrl).searchParams.get("code") || "";
          await registerPasskey(config, `${value(data, "AuthScheme") || "Enrolment"} ${code}`, fields.label || "My passkey");
          setPage({ page: "message", data: { Layout: { Title: "Passkey added", BrandName: "MemQL" }, Message: "Your passkey is ready. You can now sign in." } });
        }))}</>}</>; break;
    case "invitation": {
      // Continue, then Accept (component/identity/web/invitation.go). Continue
      // binds the invitation to this browser; identity offers Accept only to
      // the browser that continued. Any other step offers Continue, never a
      // button identity can only refuse.
      const code = value(data, "Code");
      const accepting = data.Step === "accept";
      // An invitation that names a role in an account says which account and
      // as what, worded by identity (AccountSentence), in place of the cluster
      // role it carries: for a new owner or a client's invitee that is viewer,
      // which says the opposite of what they are invited to.
      const account = value(data, "AccountSentence");
      title = value(data, "Heading") || "Accept invitation";
      body = <><p>{value(data, "Message") || account || `${value(data, "InviterName") || "An administrator"} invited ${value(data, "InviteeEmail")} to join.`}</p>
        <p>{value(data, "NextStep") || (account
          ? `This invitation is for ${value(data, "InviteeEmail")}. Expires in ${value(data, "ExpiresIn")}.`
          : `Role: ${value(data, "Role") || "Cluster default"}. Expires in ${value(data, "ExpiresIn")}.`)}</p>
        {data.StepUp === true && <p>We’ll verify your email before you receive this privileged role.</p>}
        {!data.Rejection && !accepting && <p>Only the browser where you press Continue can accept this invitation.</p>}
        {!data.Rejection && (accepting
          ? act("Accept invitation", () => submit("/invitation/accept", { code }))
          : act("Continue", () => submit("/invitation/accept", { code, intent: "continue" })))}</>; break;
    }
    case "device":
      title = deviceTitle(data);
      body = <DeviceApproval data={data} code={fields.user_code || ""} busy={busy} blocked={refreshNeeded}
        onCode={code => setFields(f => ({ ...f, user_code: code }))} submit={form => submit("/device", form)} />;
      break;
    case "logout_complete":
      title = "You’re signed out";
      body = <><p>Your session on this device has ended.</p>{act("Sign in again", () => void load("/login"))}
        {value(data, "ReturnTo") && <a className="os-link" href={value(data, "ReturnTo")}>Return to {value(data, "ReturnToLabel") || "the app"}</a>}</>;
      break;
    case "error":
      title = value(data, "Heading") || "Unable to continue";
      body = <><p>{value(data, "Message") || "Try signing in again."}</p>{act("Back to sign in", () => void load("/login"))}
        {value(data, "ErrorID") && <details className="os-identity-details"><summary>Reference</summary><p>{value(data, "ErrorID")}</p></details>}</>;
      break;
    case "me/profile":
      body = <dl>{Object.entries((data.Profile || {}) as Record<string, string>).map(([label, text]) => <div key={label}><dt>{label}</dt><dd>{text || "Not set"}</dd></div>)}</dl>; break;
    case "me/devices": case "me/settings": case "me/tokens": case "me/dashboard":
      body = <IdentityAccount page={page.page} data={data} busy={busy} error={error} pagingError={pagingError} submit={submit} navigate={load} register={() => void run(async () => {
        const bearer = await authSource.bearer(); if (!bearer) throw new Error("Sign in again to add a passkey");
        await registerPasskey(config, `Bearer ${bearer}`, "My passkey"); await load("/me/devices");
      })} />; break;
    case "legal_view": {
      // The document promises that its version and effective date are shown
      // at the top of the page; identity sends both beside the markdown.
      const version = value(data, "Version"); const effective = value(data, "EffectiveDate");
      body = <><Button onClick={() => void load(initialPath)}>Back</Button>
        {version ? <p className="os-caption">Version {version}{effective ? `, effective ${effective}` : ""}</p> : null}
        <div className="os-identity-legal"><ReactMarkdown>{value(data, "Body")}</ReactMarkdown></div></>;
      break;
    }
    default: body = page ? <p>{value(data, "Message") || "You can continue to MemQL OS."}</p> : busy ? <ContentSkeleton kind="form" label="Opening identity" /> : <p>Identity could not be opened.</p>;
  }
  const content = <>
    {data.Flash && <p className="os-identity-notice" data-tone={data.Flash.Kind} role={data.Flash.Kind === "error" ? "alert" : "status"}>{data.Flash.Message}</p>}
    {error && <div className="os-signin-problem" role="alert"><p>{error}</p>
      {refreshNeeded && <Button disabled={busy} onClick={() => void load(path)}>Refresh page</Button>}</div>}
    <div className="os-identity-fields" aria-busy={busy}>{body}</div>
    {!page && !busy && act("Retry", () => void load(initialPath))}
  </>;
  if (embedded) return <div className="os-identity-panel"><div className="os-identity-page"><Head title={title} />{content}</div></div>;
  return <IdentityFrame title={page ? title : error ? "Unable to connect" : "MemQL account"} wide={page?.page === "legal_view"}
    footer={<a className="os-link" href="/">Return to MemQL OS</a>}>{content}</IdentityFrame>;
}
