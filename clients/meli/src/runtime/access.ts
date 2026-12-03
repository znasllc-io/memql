import { record } from "../scene";
import { sameRow } from "./client";
import { api } from "../data";
import type { Identity } from "./identity";
export interface App {
  id: string;
  name: string;
}
export interface Scope {
  userId: string;
  apps: App[];
  readable: string[];
  accessKey: string;
}
export function catalog(v: unknown): Scope {
  if (
    !record(v) ||
    typeof v.userId !== "string" ||
    !v.userId ||
    !Array.isArray(v.apps) ||
    v.apps.some(
      (a) =>
        !record(a) || typeof a.id !== "string" || typeof a.name !== "string",
    ) ||
    !Array.isArray(v.readable) ||
    v.readable.some((s) => typeof s !== "string") ||
    typeof v.accessKey !== "string" ||
    !v.accessKey
  )
    throw Error("The cluster returned an invalid app catalog.");
  return {
    userId: v.userId,
    apps: v.apps as App[],
    readable: v.readable as string[],
    accessKey: v.accessKey,
  };
}
export async function readCatalog(identity: Identity, signal?: AbortSignal) {
  return catalog(await api(identity)("/meli/apps", "GET", undefined, signal));
}

// A reconnect or an HTTP retry can renew credentials while another tab signs in.
// Check the renewed token's verified scope before releasing it to existing views.
export class ScopedIdentity {
  private verified: string;
  private checking?: { token: string; done: Promise<string | null> };
  private active = true;
  constructor(
    private raw: Identity,
    private scope: Scope,
    token: string,
    private changed: () => void,
  ) {
    this.verified = token;
  }
  close() {
    this.active = false;
    this.verified = "";
  }
  private async check(token: string | null): Promise<string | null> {
    if (!this.active) return null;
    if (!token) {
      this.changed();
      return null;
    }
    if (this.verified === token) return token;
    if (this.checking?.token === token) return this.checking.done;
    const done = (async () => {
      const credentials = {
        bearer: async () => token,
        refresh: async () => null,
      };
      const next = catalog(await api(credentials)("/meli/apps"));
      if (!this.active) return null;
      if (
        !sameRow(this.scope.userId, next.userId) ||
        this.scope.accessKey !== next.accessKey
      ) {
        this.changed();
        return null;
      }
      this.verified = token;
      return token;
    })();
    this.checking = { token, done };
    try {
      return await done;
    } finally {
      if (this.checking?.done === done) this.checking = undefined;
    }
  }
  bearer = async () => this.check(await this.raw.bearer());
  refresh = async () => this.check(await this.raw.refresh());
  logout = () => this.raw.logout();
}
