import { RecordList, RecordRow } from "../../kit";
import type { MyAccount } from "./useMyAccounts";

/** The shell's one account row vocabulary, at sign-in and in Profile. */
export function AccountList({
  accounts,
  currentId,
  selectedId,
  onSelect,
  onEnter,
  entry = false,
  disabled = false,
}: {
  accounts: readonly MyAccount[];
  currentId: string;
  selectedId?: string;
  onSelect?: (account: MyAccount) => void;
  /** Entry only: Enter on a row continues with THAT account. */
  onEnter?: (account: MyAccount) => void;
  /** At entry the current id is the DEFAULT, not yet a confirmed choice. */
  entry?: boolean;
  disabled?: boolean;
}) {
  return (
    <RecordList as="ul" label={entry ? "Accounts to sign in to" : "Your accounts"} className="os-account-list">
      {accounts.map((account) => {
        const current = account.accountId === currentId;
        const selectable = onSelect !== undefined && (!current || entry);
        return (
          <li key={account.accountId} onKeyDown={onEnter === undefined ? undefined : (event) => {
            if (event.key !== "Enter" || disabled) return;
            // Prevent the row's native click as well as the outer form: one
            // Enter chooses this account once, never the previously selected one.
            event.preventDefault();
            event.stopPropagation();
            onEnter(account);
          }}>
            <RecordRow
              name={account.name}
              secondary={account.primary ? "Primary account" : undefined}
              state={current ? (entry ? "Default" : "Current") : undefined}
              tone={current ? "accent" : "muted"}
              current={current}
              selected={selectedId === account.accountId}
              disabled={disabled}
              onOpen={selectable ? () => onSelect(account) : undefined}
            >
              {account.role !== "" ? <span className="os-caption">{account.role}</span> : null}
            </RecordRow>
          </li>
        );
      })}
    </RecordList>
  );
}
