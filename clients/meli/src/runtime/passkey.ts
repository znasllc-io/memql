import { InputHint } from "../problems";
import type { Settings } from "./identity";
export class PasskeyWindowNeeded extends InputHint {
  constructor() {
    super("This browser asks for the passkey in a separate window.");
    this.name = "PasskeyWindowNeeded";
  }
}

const PASSKEY_WINDOW = "memql.passkeyWindow";

/** The browser refused the related-origin request: not a cancel by the person. */
export function relatedOriginRefused(error: unknown): boolean {
  if (!(error instanceof DOMException)) return false;
  return (
    error.name === "SecurityError" ||
    /\bRP ID\b|relying party/i.test(error.message)
  );
}

/** Whether this session's passkey prompts go to identity's window. */
export function passkeyWindowRemembered(): boolean {
  try {
    return sessionStorage.getItem(PASSKEY_WINDOW) === "1";
  } catch {
    return false;
  }
}

function refused(error: unknown): unknown {
  if (!relatedOriginRefused(error)) return error;
  try {
    sessionStorage.setItem(PASSKEY_WINDOW, "1");
  } catch {
    /* the next press meets the refusal again */
  }
  return new PasskeyWindowNeeded();
}

/** Where the browser's prompt runs: this page, or identity's window. */
export interface PasskeyPrompt {
  /** The new credential, as JSON for finish. */
  create(options: Record<string, unknown>): Promise<unknown>;
  /** The asserted credential, as JSON for finish. */
  get(options: Record<string, unknown>): Promise<unknown>;
  close(): void;
}

function promptHere(): PasskeyPrompt {
  return {
    create: async (options) => {
      const credential = (await navigator.credentials
        .create({
          publicKey: PublicKeyCredential.parseCreationOptionsFromJSON(
            options as unknown as PublicKeyCredentialCreationOptionsJSON,
          ),
        })
        .catch((error) => {
          throw refused(error);
        })) as PublicKeyCredential | null;
      if (!credential) throw new Error("No passkey was created");
      return credential.toJSON();
    },
    get: async (options) => {
      const credential = (await navigator.credentials
        .get({
          publicKey: PublicKeyCredential.parseRequestOptionsFromJSON(
            options as unknown as PublicKeyCredentialRequestOptionsJSON,
          ),
        })
        .catch((error) => {
          throw refused(error);
        })) as PublicKeyCredential | null;
      if (!credential) throw new Error("No passkey was selected");
      return credential.toJSON();
    },
    close: () => undefined,
  };
}

/**
 * Opens identity's passkey window. Call it synchronously from the press that
 * asked for the passkey, or the browser blocks the window; begin can follow,
 * since the window waits for its options.
 */
export function openPasskeyWindow(config: Settings): PasskeyPrompt {
  const origin = new URL(config.identityUrl).origin;
  const popup = window.open(
    new URL("/passkey", origin).toString(),
    "memql-passkey",
    "popup,width=520,height=640",
  );
  let markReady: () => void = () => undefined;
  const ready = new Promise<void>((resolve) => {
    markReady = resolve;
  });
  const waiting = new Set<
    (message: {
      type?: string;
      credential?: unknown;
      name?: string;
      error?: string;
    }) => void
  >();
  const receive = (event: MessageEvent) => {
    if (!popup || event.origin !== origin || event.source !== popup) return;
    const message = event.data as { type?: string } | null;
    if (message?.type === "memql-passkey:ready") markReady();
    else if (message) waiting.forEach((answer) => answer(message));
  };
  window.addEventListener("message", receive);
  const ask = (kind: "create" | "get", options: Record<string, unknown>) =>
    new Promise<unknown>((resolve, reject) => {
      if (!popup) {
        reject(
          new InputHint("Allow pop-up windows for MemQL OS, then try again."),
        );
        return;
      }
      const settle = (done: () => void) => {
        clearInterval(watch);
        waiting.delete(answer);
        done();
      };
      const answer = (message: {
        type?: string;
        credential?: unknown;
        name?: string;
        error?: string;
      }) => {
        if (message.type === "memql-passkey:credential")
          settle(() => resolve(message.credential));
        else if (message.type === "memql-passkey:failed")
          settle(() =>
            reject(
              new DOMException(
                message.error || "The passkey operation failed",
                message.name || "NotAllowedError",
              ),
            ),
          );
      };
      // Closing the window is the person's answer, as cancelling a prompt is.
      const watch = setInterval(() => {
        if (popup.closed)
          settle(() =>
            reject(
              new DOMException(
                "The passkey window was closed.",
                "NotAllowedError",
              ),
            ),
          );
      }, 400);
      waiting.add(answer);
      void ready.then(() =>
        popup.postMessage(
          { type: "memql-passkey:request", kind, publicKey: options },
          origin,
        ),
      );
    });
  return {
    create: (options) => ask("create", options),
    get: (options) => ask("get", options),
    close: () => {
      window.removeEventListener("message", receive);
      waiting.clear();
      if (popup && !popup.closed) popup.close();
    },
  };
}

export function assertionPrompt(config: Settings): PasskeyPrompt {
  return passkeyWindowRemembered() ? openPasskeyWindow(config) : promptHere();
}
