import { useCallback } from "react";
import { isRoleTestWindow } from "@znasllc-io/memql-sdk-core/identityadmin";
import { useAuthSource } from "../../auth/context";
import { useSession } from "../../chrome/access";

export interface CallkeyLink { id: string; origin: string; accountId: string; keyLabel: string }

export function useCallkeyLinkAPI() {
  const { config, access } = useSession();
  const auth = useAuthSource();
  const active = Boolean(access?.userId && config.authEnabled && !isRoleTestWindow());

  const call = useCallback(async <T,>(endpoint: string, body?: object): Promise<T> => {
    if (!active) throw new Error("Sign in with your MemQL account to manage linked Callkeys.");
    const token = await auth.bearer();
    if (!token) throw new Error("Sign in again to manage linked Callkeys.");
    const response = await fetch("/auth/webauthn/callkey/" + endpoint, {
      method: body ? "POST" : "GET", credentials: "same-origin", cache: "no-store", redirect: "error",
      headers: { Authorization: "Bearer " + token, ...(body && { "Content-Type": "application/json" }) },
      body: body && JSON.stringify(body), signal: AbortSignal.timeout(15000),
    });
    const value = await response.json();
    if (!response.ok) throw new Error(value.message || "Callkey links are temporarily unavailable.");
    return value;
  }, [active, auth]);

  return { active, call };
}
