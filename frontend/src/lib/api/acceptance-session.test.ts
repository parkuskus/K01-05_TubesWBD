import { afterEach, beforeEach, expect, it, vi } from "vitest";

beforeEach(() => {
  vi.resetModules();
  for (const [key, value] of Object.entries({
    F10_ACCEPTANCE_ORIGIN: "http://127.0.0.1:3000",
    F10_ACCEPTANCE_CONFIRM: "disposable",
    F10_ACCEPTANCE_DATABASE: "f10_unused_test",
    F10_ACCEPTANCE_TARGET_PORT: "5432",
    F10_ADMIN_PASSWORD: "synthetic-admin",
    F10_USER_PASSWORD: "synthetic-user",
    F10_TARGET_PASSWORD: "synthetic-target",
  }))
    vi.stubEnv(key, value);
});
afterEach(() => {
  vi.unstubAllGlobals();
  vi.unstubAllEnvs();
});

it("preserves padded session cookies and removes only an empty cookie value", async () => {
  const fetcher = vi
    .fn()
    .mockResolvedValueOnce(
      new Response(null, {
        status: 204,
        headers: { "Set-Cookie": "fixture_session=encoded==; Path=/; HttpOnly" },
      }),
    )
    .mockResolvedValueOnce(
      new Response(null, {
        status: 204,
        headers: { "Set-Cookie": "fixture_session=; Max-Age=0; Path=/" },
      }),
    )
    .mockResolvedValueOnce(new Response(null, { status: 204 }));
  vi.stubGlobal("fetch", fetcher);
  const { LiveSession } = await import("../../../acceptance/live-session");
  const session = new LiveSession();
  await session.forward("/api/v1/csrf");
  await session.forward("/api/v1/auth/me");
  expect(fetcher.mock.calls[1][1].headers.get("Cookie")).toBe("fixture_session=encoded==");
  await session.forward("/api/v1/auth/me");
  expect(fetcher.mock.calls[2][1].headers.has("Cookie")).toBe(false);
});

it.each([
  ["F10_ACCEPTANCE_CONFIRM", ""],
  ["F10_ACCEPTANCE_ORIGIN", "https://example.com"],
  ["F10_ACCEPTANCE_ORIGIN", "http://127.0.0.1:3000/path"],
  ["F10_ACCEPTANCE_DATABASE", "platform_dev"],
])("refuses unsafe acceptance configuration %s before HTTP", async (key, value) => {
  vi.stubEnv(key, value);
  const fetcher = vi.fn();
  vi.stubGlobal("fetch", fetcher);
  await expect(import("../../../acceptance/live-session")).rejects.toThrow();
  expect(fetcher).not.toHaveBeenCalled();
});
