// Explicit opt-in integration transport. These are real HTTP requests, never
// fixture responses. Browser layout remains a separate native-browser check.
import { ApiError } from "@/lib/api/client";

function required(name: string) {
  const value = process.env[name];
  if (!value) throw new Error(`Set ${name} for a disposable acceptance stack.`);
  return value;
}

export const origin = required("F10_ACCEPTANCE_ORIGIN");
const url = new URL(origin);
if (
  process.env.F10_ACCEPTANCE_CONFIRM !== "disposable" ||
  url.protocol !== "http:" ||
  !["localhost", "127.0.0.1", "[::1]"].includes(url.hostname) ||
  url.origin !== origin ||
  url.username ||
  url.password
) {
  throw new Error("Acceptance requires an explicitly confirmed loopback HTTP origin.");
}

export const adminPassword = required("F10_ADMIN_PASSWORD");
export const userPassword = required("F10_USER_PASSWORD");
export const targetPassword = required("F10_TARGET_PASSWORD");
export const targetDatabase = required("F10_ACCEPTANCE_DATABASE");
export const targetPort = Number(required("F10_ACCEPTANCE_TARGET_PORT"));
if (
  !/^f10_[a-z0-9_]+_test$/.test(targetDatabase) ||
  !Number.isInteger(targetPort) ||
  targetPort < 1 ||
  targetPort > 65535
) {
  throw new Error("Use a dedicated f10_*_test database and a valid fixture port.");
}

const http = globalThis.fetch;

export class LiveSession {
  private cookies = new Map<string, string>();
  private token = "";

  async forward(path: string, init: RequestInit = {}) {
    if (!path.startsWith("/api/v1/")) throw new Error("Unexpected acceptance request path.");
    const headers = new Headers(init.headers);
    headers.set("Origin", origin);
    if (this.cookies.size) headers.set("Cookie", [...this.cookies.values()].join("; "));
    const response = await http(origin + path, { ...init, headers, redirect: "error" });
    for (const cookie of response.headers.getSetCookie()) {
      const pair = cookie.split(";", 1)[0];
      const separator = pair.indexOf("=");
      const name = pair.slice(0, separator);
      if (pair.slice(separator + 1) === "") this.cookies.delete(name);
      else this.cookies.set(name, pair);
    }
    return response;
  }

  async call<T>(method: string, path: string, body?: unknown): Promise<T> {
    const response = await this.forward(`/api/v1${path}`, {
      method,
      headers: { "Content-Type": "application/json", "X-CSRF-Token": this.token },
      ...(body === undefined ? {} : { body: JSON.stringify(body) }),
    });
    if (response.status === 204) return undefined as T;
    const payload = (await response.json()) as { data: T; error?: { code?: string } };
    if (!response.ok) {
      throw new ApiError(
        "Disposable acceptance request rejected.",
        response.status,
        payload.error?.code ?? "REQUEST_FAILED",
      );
    }
    return payload.data;
  }

  async login(username = "F10Admin", password = adminPassword) {
    const csrf = await this.call<{ csrf_token: string }>("GET", "/csrf");
    this.token = csrf.csrf_token;
    await this.call("POST", "/auth/login", { username, password });
    return this;
  }
}
