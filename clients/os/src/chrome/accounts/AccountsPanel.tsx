import { useState } from "react";

import { useOsConnection } from "../../live/connection";
import { Button, Caption, Notice } from "../../kit";
import { InPlaceAsk } from "../../kit/pressHold";
import { useSession } from "../access";
import { useOs } from "../state";
import { AccountList } from "./AccountList";
import { completeAccountSwitch, switchAccount, type AccountSwitchOutcome } from "./switchAccount";
import type { MyAccount } from "./useMyAccounts";

/** Profile > Accounts, and the same shell surface when Profile is denied. */
export function AccountsPanel({ onClose }: { onClose?: () => void }) {
  const connection = useOsConnection();
  const { access, accounts } = useSession();
  const { state } = useOs();
  const [pending, setPending] = useState<MyAccount | null>(null);
  const [busy, setBusy] = useState("");
  const [error, setError] = useState<{ refused: boolean; sentence: string; detail?: string } | null>(null);
  const value = accounts?.value ?? null;
  const list = value?.accounts ?? [];
  const currentId = value?.sessionAccountId ?? access?.sessionAccountId ?? "";
  const hasOtherWindows = Object.values(state.shell.windows).some((window) => window.appId !== "profile");

  async function perform(account: MyAccount): Promise<AccountSwitchOutcome> {
    setBusy(account.accountId);
    setError(null);
    const outcome = await switchAccount(connection, account.accountId, { onRefused: accounts?.reload });
    setBusy("");
    if (outcome.ok) {
      completeAccountSwitch(access?.sessionId ?? "");
      return outcome;
    }
    setError({
      refused: outcome.refused,
      sentence: outcome.refused ? "That account is no longer available. Review the list and try again." : "The switch was not confirmed. Try again.",
      detail: outcome.error || undefined,
    });
    return outcome;
  }

  function choose(account: MyAccount) {
    setError(null);
    if (hasOtherWindows) setPending(account);
    else void perform(account);
  }

  if (accounts?.status === "unsupported" || accounts === undefined) return null;
  if (value === null && accounts.status === "reading") return <Caption>Reading your accounts</Caption>;
  if (value === null && accounts.status === "failed") {
    return <Notice tone="error" sentence="Your accounts could not be read." detail={accounts.error}>
      <Button onClick={() => accounts.reload()}>Try again</Button>
    </Notice>;
  }
  if (list.length < 2) return null;

  return (
    <section className="os-app-stack os-accounts-panel" aria-label="Accounts">
      <p className="os-caption">Choose which account this session acts in.</p>
      <AccountList accounts={list} currentId={currentId} disabled={busy !== ""} onSelect={(account) => { if (account.accountId !== currentId) choose(account); }} />
      {pending ? (
        <InPlaceAsk>
          <Notice tone="warn" sentence={`Switch to ${pending.name}? Your open windows close.`}>
            <div className="os-panel-actions">
              <Button tone="primary" busy={busy === pending.accountId} busyLabel="Switching" onClick={async () => {
                const account = pending;
                const outcome = await perform(account);
                if (!outcome.ok) setPending(null);
              }}>Switch</Button>
              <Button disabled={busy !== ""} onClick={() => setPending(null)}>Cancel</Button>
            </div>
          </Notice>
        </InPlaceAsk>
      ) : null}
      {error ? <Notice tone="warn" sentence={error.sentence} detail={error.detail} /> : null}
      {accounts.status === "failed" && value !== null ? <Notice tone="error" sentence="The account list could not be refreshed." detail={accounts.error}>
        <Button onClick={() => accounts.reload()}>Try again</Button>
      </Notice> : null}
      {onClose ? <div className="os-panel-actions"><Button onClick={onClose}>Close</Button></div> : null}
    </section>
  );
}
