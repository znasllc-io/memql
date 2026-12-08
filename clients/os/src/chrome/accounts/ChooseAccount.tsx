import { useEffect, useState, type FormEvent } from "react";

import { Button, Notice } from "../../kit";
import { EntryLayout } from "../../kit/EntryLayout";
import { EntryPending } from "../../kit/EntryPending";
import { Mark } from "../Mark";
import { AccountList } from "./AccountList";
import type { AccountSwitchOutcome } from "./switchAccount";
import type { MyAccount, MyAccountsData } from "./useMyAccounts";

/** The post-auth choice. No desktop is mounted until the engine confirms it. */
export function ChooseAccount({
  value,
  choose,
  onSignOut,
}: {
  value: MyAccountsData;
  choose: (accountId: string) => Promise<AccountSwitchOutcome>;
  onSignOut: () => void;
}) {
  const first = value.accounts[0]?.accountId ?? "";
  const [selectedId, setSelectedId] = useState(value.sessionAccountId || first);
  const [busy, setBusy] = useState(false);
  const [complete, setComplete] = useState(false);
  const [error, setError] = useState<{ refused: boolean; sentence: string } | null>(null);

  useEffect(() => {
    if (value.accounts.some((account) => account.accountId === selectedId)) return;
    setSelectedId(value.accounts.some((account) => account.accountId === value.sessionAccountId) ? value.sessionAccountId : first);
  }, [value, selectedId, first]);

  async function submit(event?: FormEvent, accountId = selectedId) {
    event?.preventDefault();
    if (busy || accountId === "") return;
    setBusy(true);
    setError(null);
    const outcome = await choose(accountId);
    if (outcome.ok) {
      // The reload starts a fresh connection. Never draw the old account's desk
      // in between, including in a harness whose reload is only observed.
      setComplete(true);
      return;
    }
    setError({
      refused: outcome.refused,
      sentence: outcome.refused ? "That account is no longer available. Choose one still listed." : "The account was not chosen. Try again.",
    });
    setBusy(false);
  }

  if (complete) return <EntryPending label="Opening your account" />;

  return (
    <EntryLayout>
      <main className="os-core-gate os-account-choice" data-os-account-choice>
        <div className="os-core-gate-column">
          <span className="os-core-gate-mark" aria-hidden><Mark className="os-ask-mark" /></span>
          <h1 className="os-core-gate-head">Choose an account</h1>
          <p className="os-core-gate-body">Your last account is selected. You can choose another before continuing.</p>
          <form
            onSubmit={(event) => void submit(event)}
            onKeyDown={(event) => {
              if (event.key !== "Enter" || event.repeat || busy) return;
              // Account rows handle Enter themselves, naming their own account.
              // Continue and the frame around the list use the current selection.
              event.preventDefault();
              void submit();
            }}
          >
            <AccountList
              entry
              accounts={value.accounts}
              currentId={value.sessionAccountId}
              selectedId={selectedId}
              disabled={busy}
              onSelect={(account: MyAccount) => { setSelectedId(account.accountId); setError(null); }}
              onEnter={(account) => {
                setSelectedId(account.accountId);
                void submit(undefined, account.accountId);
              }}
            />
            {error ? <Notice tone="warn" sentence={error.sentence} /> : null}
            <div className="os-panel-actions">
              <Button tone="primary" type="submit" disabled={busy || selectedId === ""} busy={busy} busyLabel="Continuing">Continue</Button>
            </div>
          </form>
          <div className="os-core-gate-out"><Button onClick={onSignOut}>Sign out</Button></div>
        </div>
      </main>
    </EntryLayout>
  );
}
