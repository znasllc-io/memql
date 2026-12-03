// Only a reference supplied in a structured error envelope can identify an
// incident. An ERR-looking substring in a diagnostic or model answer cannot.
export function supportId(source: unknown): string | undefined {
  if (typeof source !== "object" || source === null) return;
  const fields = source as Record<string, unknown>;
  const metadata = fields.metadata as Record<string, unknown> | undefined;
  return [fields.errorId, fields.error_id, metadata?.errorId].find(
    (id): id is string =>
      typeof id === "string" && /^ERR-[0-9a-f]{6}$/.test(id),
  );
}

export function temporaryFailure(source: unknown): boolean {
  if (source instanceof TypeError ||
      (source instanceof DOMException && ["NetworkError", "TimeoutError"].includes(source.name)))
    return true;
  if (!source || typeof source !== "object") return false;
  const failure = source as { status?: number; reason?: unknown };
  return failure.reason === "transport" ||
    (typeof failure.status === "number" && (failure.status >= 500 || failure.status === 429));
}

export class MeliFailure extends Error {
  readonly errorId?: string;
  constructor(message: string, source?: unknown) {
    super(message);
    this.errorId = supportId(source);
  }
}

// Use this only for validation and guidance written by Meli itself.
export class InputHint extends Error {}
export type MeliMessage = string | MeliFailure;

export function problem(source: unknown, message: string): MeliMessage {
  if (source instanceof InputHint) return source.message;
  if (source instanceof MeliFailure) return source;
  return new MeliFailure(message, source);
}
export const messageText = (value: MeliMessage) =>
  typeof value === "string" ? value : value.message;
export const workFailure = "Meli couldn’t finish this work.";
