import { act, cleanup, renderHook } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { failureRecovery, readLayoutRecovery, remainingWait, useRecoveryCountdown } from "../src/generationRecovery";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

it("ticks from a server-calibrated deadline and catches up after a suspended tab resumes", () => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date("2032-06-01T09:00:00Z"));
  const serverTime = "2026-12-03T22:57:55Z", retryAt = "2026-12-04T00:00:00Z";
  const wait = readLayoutRecovery(new Response(null, { status: 429 }), {
    recovery: { kind: "retryAfter", serverTime, retryAt },
  });
  expect(remainingWait(wait)).toBe(3725000);
  const { result } = renderHook(() => useRecoveryCountdown(wait));
  expect(result.current).toBe("1h 03m");
  act(() => vi.advanceTimersByTime(65000));
  expect(result.current).toBe("1h 01m");
  act(() => vi.advanceTimersByTime(61000));
  expect(result.current).toBe("59m 59s");
  // Simulate a frozen timer and a device sleep, with no intermediate ticks.
  vi.setSystemTime(Date.now() + 3597000);
  act(() => window.dispatchEvent(new Event("pageshow")));
  expect(result.current).toBe("2s");
  act(() => vi.advanceTimersByTime(2000));
  expect(result.current).toBeUndefined();
});

it("supports previous Retry-After headers and offers only applicable request recovery", () => {
  vi.useFakeTimers();
  const now = "Thu, 03 Dec 2026 23:59:50 GMT";
  for (const header of ["10", "Fri, 04 Dec 2026 00:00:00 GMT"]) {
    const response = new Response(null, { status: 429, headers: { Date: now, "Retry-After": header } });
    expect(remainingWait(readLayoutRecovery(response, null))).toBe(10000);
  }
  expect(readLayoutRecovery(new Response(null, {status: 429}), {}).kind).toBe("none");
  expect(failureRecovery({status: 403}).kind).toBe("none");
  expect(failureRecovery({status: 422}).kind).toBe("revise");
  expect(failureRecovery({status: 410}).kind).toBe("newAttempt");
  expect(failureRecovery(new TypeError("offline")).kind).toBe("retry");
});
