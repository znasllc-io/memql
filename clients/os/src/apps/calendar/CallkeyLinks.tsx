import { useCallback, useEffect, useRef, useState } from "react";
import { useCallkeyLinkAPI, type CallkeyLink } from "./linkAPI";
import { assertionPrompt, PasskeyWindowNeeded } from "../../auth/passkeys";
import { useSession } from "../../chrome/access";
import { Button, Caption, DetailsSection, Notice, SettingRow } from "../../kit";
import { takeCallkeyRequest } from "./openCalendar";

interface Approval { challengeId: string; origin: string; action: "link" | "access"; keyLabel: string; accountId: string; requestOptions: { publicKey: Record<string, unknown> } }

export function CallkeyLinks() {
  const { config } = useSession();
  const { active, call } = useCallkeyLinkAPI();
  const [links, setLinks] = useState<CallkeyLink[]>();
  const [review, setReview] = useState<Approval>();
  const [notice, setNotice] = useState("");
  const [problem, setProblem] = useState("");
  const [unlink, setUnlink] = useState("");
  const [working, setWorking] = useState(false);
  const [needsWindow, setNeedsWindow] = useState(false);
  const [request, setRequest] = useState("");
  const begun = useRef<Promise<Approval> | null>(null);
  const mounted = useRef(true);
  const load = useCallback(async () => {
    try {
      const result = await call<{links: CallkeyLink[]}>("links");
      if (mounted.current) setLinks(result.links);
    } catch (error) { if (mounted.current) setProblem(errorText(error)); }
  }, [call]);
  useEffect(() => {
    mounted.current = true;
    const parked = takeCallkeyRequest();
    if (parked) setRequest(parked);
    if (active) void load();
    return () => { mounted.current = false; };
  }, [load, active]);

  useEffect(() => {
    if (!request || !active) return;
    let current = true;
    // The begin handle is single-use. Share the result across StrictMode
    // effect replay so only one challenge is consumed.
    begun.current ??= call<Approval>("begin", { requestId: request });
    begun.current.then(value => {
      if (current) setReview(value);
    }).catch(error => { if (current) setProblem(errorText(error)); });
    return () => { current = false; };
  }, [request, call, active]);

  async function approve() {
    if (!review || working) return;
    setWorking(true); setProblem("");
    try {
      const opener = window.opener;
      if (!opener || opener.closed) throw new Error("Reopen this request from Callkey.");
      const prompt = assertionPrompt(config);
      let credential: unknown;
      try { credential = await prompt.get(review.requestOptions.publicKey); }
      finally { prompt.close(); }
      const answer = await call<{origin: string; grant: string}>("finish", { challengeId: review.challengeId, credential });
      if (answer.origin !== review.origin || !answer.grant) throw new Error("The approval could not be returned. Start again in Callkey.");
      opener.postMessage({ type: "memql-callkey:approval", requestId: request, grant: answer.grant }, answer.origin);
      setReview(undefined); setNotice("Approved. Return to the Callkey tab to finish.");
    } catch (error) {
      if (error instanceof PasskeyWindowNeeded) setNeedsWindow(true);
      setProblem(errorText(error));
    } finally { setWorking(false); }
  }

  return <DetailsSection title="Linked Callkeys">
    {review && <div>
      <p>{review.action === "link" ? `Link ${review.keyLabel || "Callkey"} (${review.accountId}) at ${review.origin}?` : `Sign in to a linked Callkey at ${review.origin}?`}</p>
      {review.action === "link" && <Caption>Booking pages will use your busy times. Bookings will appear in this calendar, and your MemQL account can open this Callkey.</Caption>}
      <Button tone="primary" onClick={approve} busy={working}>{needsWindow ? "Open passkey window" : "Approve with MemQL passkey"}</Button>
    </div>}
    {problem && <Notice tone="error" sentence={problem} />}
    {notice && <p role="status">{notice}</p>}
    {links?.map(link => <SettingRow key={link.id} label={link.keyLabel || "Callkey"}>
      <span>{link.origin} · {link.accountId}</span>
      {unlink === link.id ? <div>
        <Caption>Unlinking ends access through MemQL and stops future calendar sync. Your Callkey passkeys still open this account.</Caption>
        <Button onClick={() => setUnlink("")}>Keep link</Button>
        <Button tone="danger" onClick={async () => {
          try {
            await call("unlink", { id: link.id }); setUnlink(""); setProblem(""); await load();
          } catch (error) { setProblem(errorText(error)); }
        }}>Unlink Callkey</Button>
      </div> : <Button onClick={() => setUnlink(link.id)}>Unlink</Button>}
    </SettingRow>)}
    {links?.length === 0 && <Caption>No linked Callkeys. To link one, open its Callkey settings and choose Link to MemQL.</Caption>}
    {active && <Button onClick={() => { setProblem(""); return load(); }}>Refresh links</Button>}
    {!active && <Caption>Sign in with your own MemQL account to manage Callkeys.</Caption>}
  </DetailsSection>;
}

function errorText(error: unknown) {
  if (error instanceof DOMException && error.name === "NotAllowedError") return "Passkey approval was cancelled. You can try again.";
  return error instanceof Error ? error.message : "The Callkey request could not be completed.";
}
