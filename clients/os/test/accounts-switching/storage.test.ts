import { afterEach, describe, expect, it } from "vitest";

import { LocalEmailSettingsStore, DEFAULT_EMAIL_SETTINGS } from "../../src/apps/email/settings";
import { LocalFilesSettingsStore, DEFAULT_FILES_SETTINGS } from "../../src/apps/files/settings";
import { ASK_SETTINGS_KEY, DEFAULT_ASK_SETTINGS, LocalAskSettingsStore } from "../../src/apps/settings/askSettings";
import { LocalResumeStore, UPLOAD_RESUME_KEY } from "../../src/items/uploadResume";
import type { ProfileAccess } from "../../src/modules/profile/access";
import {
  accountStorageKey,
  accountStorageScopeFor,
  readAccountStorage,
  setAccountStorageScope,
} from "../../src/system/accountStorage";
import { DESKTOP_STORE_KEY, LocalDesktopStore, type DesktopDocument } from "../../src/system/store";

function memory() {
  const values = new Map<string, string>();
  return {
    values,
    getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => { values.set(key, value); },
  };
}

function access(accountId: string, personId = "person-1"): ProfileAccess {
  return {
    userId: personId, primaryEmail: "person@example.test", role: "owner", roleName: "Owner", rank: 400,
    sessionAccountId: accountId, sessionAccountSetBy: "chosen",
  };
}

function document(id: string): DesktopDocument {
  return {
    version: 1,
    desks: [{ id, createdBy: "user" }],
    activeDeskId: id,
    surfaces: { [id]: { items: {}, positions: {} } },
    dock: { pinned: [id] },
    themePack: "graphite",
    installedPacks: [],
  };
}

afterEach(() => setAccountStorageScope(null));

describe("account-local browser state", () => {
  it("keys by BOTH person and account, with an explicit no-account partition", () => {
    const self = accountStorageScopeFor(access("self"))!;
    const acme = accountStorageScopeFor(access("acme"))!;
    const otherPerson = accountStorageScopeFor(access("self", "person-2"))!;
    expect(accountStorageKey("memql-os-files-v1", self)).not.toBe(accountStorageKey("memql-os-files-v1", acme));
    expect(accountStorageKey("memql-os-files-v1", self)).not.toBe(accountStorageKey("memql-os-files-v1", otherPerson));
    expect(accountStorageKey("memql-os-files-v1", accountStorageScopeFor(access("")))).toContain(":a:none");
    expect(accountStorageKey("memql-os-files-v1", null)).toBe("memql-os-files-v1");
  });

  it("migrates the real desktop's old value once, then isolates later accounts", () => {
    const storage = memory();
    storage.setItem(DESKTOP_STORE_KEY, JSON.stringify(document("legacy-desk")));
    const self = new LocalDesktopStore(storage, DESKTOP_STORE_KEY, accountStorageScopeFor(access("self")));
    expect(self.load()?.activeDeskId).toBe("legacy-desk");
    // Retained for an older bundle during a roll, but never inherited again.
    expect(storage.getItem(DESKTOP_STORE_KEY)).not.toBeNull();
    const acme = new LocalDesktopStore(storage, DESKTOP_STORE_KEY, accountStorageScopeFor(access("acme")));
    expect(acme.load()).toBeNull();
    acme.save(document("acme-desk"));
    expect(acme.load()?.activeDeskId).toBe("acme-desk");
    expect(self.load()?.activeDeskId).toBe("legacy-desk");
  });

  it("isolates app views and stored client scope in their real stores", () => {
    const storage = memory();
    setAccountStorageScope(access("self"));
    const files = new LocalFilesSettingsStore(storage);
    files.save({ ...DEFAULT_FILES_SETTINGS, defaultSort: "oldest" });
    const email = new LocalEmailSettingsStore(storage);
    email.save({ ...DEFAULT_EMAIL_SETTINGS, statisticsScope: "self" });

    setAccountStorageScope(access("acme"));
    expect(new LocalFilesSettingsStore(storage).load().defaultSort).toBe("newest");
    expect(new LocalEmailSettingsStore(storage).load().statisticsScope).toBe("");
    email.save({ ...DEFAULT_EMAIL_SETTINGS, statisticsScope: "acme" });

    setAccountStorageScope(access("self"));
    expect(new LocalFilesSettingsStore(storage).load().defaultSort).toBe("oldest");
    expect(new LocalEmailSettingsStore(storage).load().statisticsScope).toBe("self");
  });

  it("does not leak upload-resume records into another account", () => {
    const storage = memory();
    const file = new File(["bytes"], "report.txt", { lastModified: 1 });
    setAccountStorageScope(access("self"));
    new LocalResumeStore(storage, () => 1).remember(file, "upload-self");
    setAccountStorageScope(access("acme"));
    expect(new LocalResumeStore(storage, () => 1).recall(file)).toBeNull();
    expect([...storage.values.keys()].some((key) => key.startsWith(`${UPLOAD_RESUME_KEY}:u:`))).toBe(true);
  });

  it("keeps Ask preferences person-scoped", () => {
    const storage = memory();
    const askStorage = storage as unknown as Storage;
    setAccountStorageScope(access("self"));
    new LocalAskSettingsStore(askStorage).save({ ...DEFAULT_ASK_SETTINGS, commit: "send" });
    setAccountStorageScope(access("acme"));
    expect(new LocalAskSettingsStore(askStorage).load().commit).toBe("send");
    expect(storage.getItem(ASK_SETTINGS_KEY)).not.toBeNull();
  });

  it("keeps the unkeyed store on an old engine and never migrates there", () => {
    const storage = memory();
    const oldAccess: ProfileAccess = { ...access("self"), sessionAccountId: undefined, sessionAccountSetBy: undefined };
    setAccountStorageScope(oldAccess);
    storage.setItem("memql-os-files-v1", "legacy");
    expect(readAccountStorage(storage, "memql-os-files-v1")).toBe("legacy");
    expect([...storage.values.keys()]).toEqual(["memql-os-files-v1"]);
  });
});
