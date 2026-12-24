import type { Project, ResourceList, Session, SessionIdentity } from "@/types";

const TOKEN_KEY = "eulermaker.session.token";
export const JOB_LIST_INCLUDE_FIELDS = "metadata,status.phase,status.runner,status.startTime,status.endTime";

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly translationKey: string,
    readonly code?: string,
    readonly serverMessage?: string,
    readonly causes: string[] = [],
  ) {
    super(translationKey);
  }
}

export function readToken(): string {
  return sessionStorage.getItem(TOKEN_KEY) || "";
}

export function saveToken(token: string): void {
  if (token) sessionStorage.setItem(TOKEN_KEY, token);
  else sessionStorage.removeItem(TOKEN_KEY);
}

export async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const headers = new Headers(init.headers);
  headers.set("Accept", "application/json");
  const token = readToken();
  if (token) headers.set("Authorization", `Bearer ${token}`);
  if (init.body && !headers.has("Content-Type")) headers.set("Content-Type", "application/json");

  const response = await fetch(path, { ...init, headers });
  if (!response.ok) {
    const body: unknown = await response.json().catch(() => null);
    const reason = body && typeof body === "object" && "reason" in body ? body.reason : undefined;
    let key = reason === "FullBuildRequired" ? "project.fullBuildRequired" : errorKeyForStatus(response.status);
    const code = body && typeof body === "object" && "code" in body && typeof body.code === "string" ? body.code : undefined;
    const serverMessage = body && typeof body === "object" && "message" in body && typeof body.message === "string" ? body.message : undefined;
    const details = body && typeof body === "object" && "details" in body ? body.details : undefined;
    const rawCauses = details && typeof details === "object" && "causes" in details ? details.causes : undefined;
    const causes = Array.isArray(rawCauses) ? rawCauses.flatMap(cause =>
      cause && typeof cause === "object" && typeof cause.reason === "string" ? [cause.reason] : []) : [];
    if (response.status === 403) {
      if (causes.includes("LastProjectOwner")) key = "errors.lastProjectOwner";
      if (causes.includes("ProjectQuotaExceeded")) key = "errors.projectQuotaExceeded";
    }
    throw new ApiError(response.status, key, code, serverMessage, causes);
  }
  if (response.status === 204) return undefined as T;
  return (await response.json()) as T;
}

export async function list<T>(path: string, signal?: AbortSignal): Promise<{ items: T[]; next: string; remaining?: number }> {
  const response = await request<ResourceList<T>>(path, { signal });
  return {
    items: Array.isArray(response.items) ? response.items : [],
    next: response.metadata?.continue || "",
    remaining: response.metadata?.remainingItemCount,
  };
}

export async function createProject(project: Project): Promise<Project> {
  return request<Project>("/apis/ebs/v1/projects", {
    method: "POST",
    body: JSON.stringify(project),
  });
}

export async function login(username: string, password: string): Promise<Session> {
  const response = await request<{ token: string; expiresIn: number }>("/auth/login", {
    method: "POST",
    body: JSON.stringify({ username, password }),
  });
  saveToken(response.token);
  try {
    return await checkSession();
  } catch (error) {
    saveToken("");
    throw error;
  }
}

export async function registerUser(input: { username: string; password: string; displayName: string; email: string }): Promise<void> {
  await request<{ username: string }>("/auth/register", {
    method: "POST",
    body: JSON.stringify(input),
  });
}

export async function checkSession(): Promise<Session> {
  const response = await request<{
    identity: SessionIdentity;
    expiresAt?: number;
  }>("/auth/check", { method: "POST" });
  return { token: readToken(), identity: response.identity, expiresAt: response.expiresAt };
}

// Validate the new token before replacing a previously authenticated session.
export async function acceptOAuthToken(token: string): Promise<Session> {
  if (!token) throw new ApiError(401, "errors.unauthorized");
  const response = await fetch("/auth/check", {
    method: "POST", credentials: "omit", cache: "no-store",
    headers: { Accept: "application/json", Authorization: `Bearer ${token}` },
    signal: AbortSignal.timeout(15000),
  });
  if (!response.ok) throw new ApiError(response.status, errorKeyForStatus(response.status));
  const body = await response.json() as { identity: SessionIdentity; expiresAt?: number };
  saveToken(token);
  return { token, identity: body.identity, expiresAt: body.expiresAt };
}

export function errorTranslationKey(error: unknown, fallback = "errors.requestFailed"): string {
  return error instanceof ApiError ? error.translationKey : fallback;
}

function errorKeyForStatus(status: number): string {
  if (status === 400) return "errors.badRequest";
  if (status === 401) return "errors.unauthorized";
  if (status === 403) return "errors.forbidden";
  if (status === 404) return "errors.notFound";
  if (status === 409) return "errors.conflict";
  if (status === 422) return "errors.badRequest";
  if (status === 429) return "errors.rateLimited";
  return status >= 500 ? "errors.unavailable" : "errors.requestFailed";
}
