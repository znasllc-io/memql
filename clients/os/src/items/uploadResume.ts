import { readAccountStorage, writeAccountStorage } from "../system/accountStorage";

// The resume ledger (design D3): which chunked session belongs to which host
// file, across reloads.
//
// The key is `(name, size, lastModified)` -- the three facts a re-dropped
// File carries that survive a browser restart -- plus the TARGET ARTIFACT when
// there is one (epic memql#4806, design D12). No File System Access handle
// persistence: Safari has none, and the re-drop flow is the honest
// cross-browser resume. Entries purge after 7 days, matching the server-side
// staging GC -- a session older than that has nothing left to resume into.
//
// THE TARGET IS PART OF THE KEY BECAUSE THE THREE FILE FACTS DO NOT SEPARATE
// TWO DIFFERENT UPLOADS OF ONE FILE. Drop `report.pdf` as a fresh upload, then
// drop the same `report.pdf` as a new version of an existing artifact: without
// the target, the second drop RECALLS the first session -- which carries no
// target -- and the version silently lands as a second artifact. Appended only
// when non-empty, so entries written for fresh uploads keep the keys they
// have.

export interface ResumeStore {
  /** The remembered session for this file (against this target, if any), or null. */
  recall(file: File, targetArtifactId?: string): string | null;
  remember(file: File, uploadId: string, targetArtifactId?: string): void;
  forget(file: File, targetArtifactId?: string): void;
}

const PURGE_AFTER_MS = 7 * 24 * 60 * 60 * 1000;

export const UPLOAD_RESUME_KEY = "memql-os-upload-resume-v1";

// The key's field separator, written as the six-character ESCAPE for U+0000
// and never pasted as the byte itself.
//
// It used to be the raw byte, and the cost was exactly what the OS README
// records for the tree walker's own separator: one control character makes the
// whole file BINARY to grep and to every repo-walking gate, so a search for
// anything in it comes back empty while its tests stay green. NUL is kept as
// the value -- it is the one character a filename cannot contain, which is
// what makes the key unambiguous -- and the SPELLING is what changed, so every
// key already in a browser's localStorage still resolves.
const SEP = "\u0000";

function keyOf(file: File, targetArtifactId?: string): string {
  const base = `${file.name}${SEP}${file.size}${SEP}${file.lastModified}`;
  const target = (targetArtifactId ?? "").trim();
  return target === "" ? base : `${base}${SEP}->${SEP}${target}`;
}

interface Ledger {
  version: 1;
  entries: Record<string, { uploadId: string; at: number }>;
}

function sanitize(raw: unknown, now: number): Ledger {
  const empty: Ledger = { version: 1, entries: {} };
  if (raw === null || typeof raw !== "object") return empty;
  const doc = raw as Partial<Ledger>;
  if (doc.version !== 1 || doc.entries === null || typeof doc.entries !== "object") return empty;
  const entries: Ledger["entries"] = {};
  for (const [key, entry] of Object.entries(doc.entries ?? {})) {
    if (!entry || typeof entry.uploadId !== "string" || typeof entry.at !== "number") continue;
    if (now - entry.at > PURGE_AFTER_MS) continue;
    entries[key] = { uploadId: entry.uploadId, at: entry.at };
  }
  return { version: 1, entries };
}

export class LocalResumeStore implements ResumeStore {
  constructor(
    private readonly storage: Pick<Storage, "getItem" | "setItem"> | null | undefined = globalThis.localStorage,
    private readonly now: () => number = Date.now,
    private readonly key: string = UPLOAD_RESUME_KEY,
  ) {}

  private load(): Ledger {
    try {
      const raw = readAccountStorage(this.storage, this.key);
      if (!raw) return { version: 1, entries: {} };
      return sanitize(JSON.parse(raw), this.now());
    } catch {
      return { version: 1, entries: {} };
    }
  }

  private save(ledger: Ledger): void {
    try {
      writeAccountStorage(this.storage, this.key, JSON.stringify(ledger));
    } catch {
      // Best-effort: losing a resume record costs a re-upload, not data.
    }
  }

  recall(file: File, targetArtifactId?: string): string | null {
    return this.load().entries[keyOf(file, targetArtifactId)]?.uploadId ?? null;
  }

  remember(file: File, uploadId: string, targetArtifactId?: string): void {
    const ledger = this.load();
    ledger.entries[keyOf(file, targetArtifactId)] = { uploadId, at: this.now() };
    this.save(ledger);
  }

  forget(file: File, targetArtifactId?: string): void {
    const ledger = this.load();
    delete ledger.entries[keyOf(file, targetArtifactId)];
    this.save(ledger);
  }
}

/** Test double with the same contract and no storage. */
export class InMemoryResumeStore implements ResumeStore {
  private entries = new Map<string, string>();
  recall(file: File, targetArtifactId?: string): string | null {
    return this.entries.get(keyOf(file, targetArtifactId)) ?? null;
  }
  remember(file: File, uploadId: string, targetArtifactId?: string): void {
    this.entries.set(keyOf(file, targetArtifactId), uploadId);
  }
  forget(file: File, targetArtifactId?: string): void {
    this.entries.delete(keyOf(file, targetArtifactId));
  }
}
