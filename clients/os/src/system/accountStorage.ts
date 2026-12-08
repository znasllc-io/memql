import type { ProfileAccess } from "../modules/profile/access";

/** Person + session account. Null keeps the legacy behavior for an old engine. */
export interface AccountStorageScope {
  personId: string;
  /** "none" is the real no-account answer, not an absent scope. */
  accountId: string;
}

let activeScope: AccountStorageScope | null = null;

export function accountStorageScopeFor(access: ProfileAccess | null): AccountStorageScope | null {
  const personId = access?.userId.trim() ?? "";
  const setBy = access?.sessionAccountSetBy?.trim() ?? "";
  // No set-by field means an engine that predates the feature. Do not migrate
  // or hide the old desktop while talking to it.
  if (personId === "" || setBy === "") return null;
  return { personId, accountId: access?.sessionAccountId?.trim() || "none" };
}

export function accountStorageScopeKey(access: ProfileAccess | null): string {
  const scope = accountStorageScopeFor(access);
  return scope === null ? "" : `${encodeURIComponent(scope.personId)}:${encodeURIComponent(scope.accountId)}`;
}

/** SessionScope installs this; app stores deliberately read it at call time. */
export function setAccountStorageScope(access: ProfileAccess | null): void {
  activeScope = accountStorageScopeFor(access);
}

export function accountStorageKey(base: string, scope: AccountStorageScope | null = activeScope): string {
  if (scope === null) return base;
  return `${base}:u:${encodeURIComponent(scope.personId)}:a:${encodeURIComponent(scope.accountId)}`;
}

function migrationKey(base: string): string {
  return `${base}:account-migration-v1`;
}

export type AccountStorage = Pick<Storage, "getItem" | "setItem"> | null | undefined;

/**
 * Read the current person/account's raw value. The first current-engine scope
 * inherits an old unkeyed value ONCE; the marker prevents the same legacy value
 * appearing again in every other account. The old value is left for an older
 * bundle during a rolling deployment, and the marker makes that safe.
 */
export function readAccountStorage(storage: AccountStorage, base: string, scope: AccountStorageScope | null = activeScope): string | null {
  if (storage == null) return null;
  if (scope === null) return storage.getItem(base);
  const key = accountStorageKey(base, scope);
  const existing = storage.getItem(key);
  if (existing !== null) return existing;
  if (storage.getItem(migrationKey(base)) !== null) return null;
  const legacy = storage.getItem(base);
  if (legacy === null) return null;
  storage.setItem(key, legacy);
  storage.setItem(migrationKey(base), key);
  return legacy;
}

export function writeAccountStorage(storage: AccountStorage, base: string, value: string, scope: AccountStorageScope | null = activeScope): void {
  storage?.setItem(accountStorageKey(base, scope), value);
}
