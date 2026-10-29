import http, { type ClientRequest, type IncomingMessage, type RequestOptions } from "node:http";

export type Image = "claude" | "codex" | "opencode" | "antigravity";
export type InstanceState = "starting" | "running" | "stopping";

export interface Instance {
  name: string;
  image: Image;
  sessionId: string;
  cwd: string;
  state: InstanceState;
  createdAt: string;
}

export interface Event {
  instance: string;
  payload: Readonly<Record<string, unknown>>;
}

export interface CreateOptions {
  name: string;
  cwd?: string;
  environment?: Readonly<Record<string, string>>;
  /** ACP MCP server definitions, declared on every session the instance opens. */
  mcpServers?: ReadonlyArray<Readonly<Record<string, unknown>>>;
}

export interface ReconnectOptions extends CreateOptions {
  session: string;
}

export class EngineError extends Error {
  constructor(
    message: string,
    readonly status: number,
  ) {
    super(message);
  }
}

export function defaultHost(): string {
  if (process.env.PADDOCK_HOST) return process.env.PADDOCK_HOST;
  if (process.platform === "win32") return "npipe:////./pipe/paddock_engine";
  const runtime = process.env.XDG_RUNTIME_DIR || `/tmp/paddock-${process.getuid?.() ?? 0}`;
  return `unix://${runtime}/paddock.sock`;
}

export class Client {
  constructor(readonly host = defaultHost()) {}

  async run(image: Image, options: CreateOptions): Promise<Instance> {
    return this.create("", image, options);
  }

  async resume(image: Image, options: ReconnectOptions): Promise<Instance> {
    return this.create("resume", image, options);
  }

  load(image: Image, options: ReconnectOptions): AsyncIterable<Event> {
    return this.stream("POST", "/instances/load", this.createBody(image, options));
  }

  async ps(): Promise<Instance[]> {
    return this.jsonRequest<Instance[]>("GET", "/instances");
  }

  exec(name: string, frame: Readonly<Record<string, unknown>>): AsyncIterable<Event> {
    return this.stream("POST", `/instances/${encodeURIComponent(name)}/exec`, frame);
  }

  logs(name: string, options: { tail?: number; follow?: boolean } = {}): AsyncIterable<Event> {
    const query = new URLSearchParams({ follow: String(options.follow ?? false) });
    if (options.tail !== undefined) query.set("tail", String(options.tail));
    return this.stream("GET", `/instances/${encodeURIComponent(name)}/logs?${query}`);
  }

  async stop(name: string): Promise<void> {
    await this.jsonRequest("POST", `/instances/${encodeURIComponent(name)}/stop`);
  }

  private async create(mode: string, image: Image, options: CreateOptions | ReconnectOptions): Promise<Instance> {
    const path = `/instances${mode ? `/${mode}` : ""}`;
    return this.jsonRequest<Instance>("POST", path, this.createBody(image, options));
  }

  private createBody(image: Image, options: CreateOptions | ReconnectOptions): Record<string, unknown> {
    return {
      name: options.name,
      image,
      cwd: options.cwd ?? process.cwd(),
      ...(options.environment ? { environment: options.environment } : {}),
      ...(options.mcpServers?.length ? { mcpServers: options.mcpServers } : {}),
      ...(hasSession(options) ? { sessionId: options.session } : {}),
    };
  }

  private async jsonRequest<T = undefined>(method: string, path: string, body?: unknown): Promise<T> {
    const response = await this.request(method, path, body);
    const data = await readAll(response);
    checkResponse(response, data);
    if (!data.length) return undefined as T;
    return JSON.parse(data.toString("utf8")) as T;
  }

  private async *stream(method: string, path: string, body?: unknown): AsyncIterable<Event> {
    const response = await this.request(method, path, body);
    if ((response.statusCode ?? 500) >= 400) {
      const data = await readAll(response);
      checkResponse(response, data);
    }
    let pending = "";
    response.setEncoding("utf8");
    for await (const chunk of response) {
      pending += chunk;
      for (;;) {
        const newline = pending.indexOf("\n");
        if (newline < 0) break;
        const line = pending.slice(0, newline).trim();
        pending = pending.slice(newline + 1);
        if (line) yield JSON.parse(line) as Event;
      }
    }
    if (pending.trim()) yield JSON.parse(pending) as Event;
  }

  private request(method: string, path: string, body?: unknown): Promise<IncomingMessage> {
    const payload = body === undefined ? undefined : Buffer.from(JSON.stringify(body));
    const options = this.requestOptions(method, `/v1${path}`);
    if (payload) {
      options.headers = { "content-type": "application/json", "content-length": payload.length };
    }
    return new Promise((resolve, reject) => {
      const request: ClientRequest = http.request(options, resolve);
      request.once("error", reject);
      if (payload) request.write(payload);
      request.end();
    });
  }

  private requestOptions(method: string, path: string): RequestOptions {
    if (this.host.startsWith("unix://")) {
      return { method, path, socketPath: this.host.slice("unix://".length) };
    }
    if (this.host.startsWith("npipe://")) {
      return { method, path, socketPath: namedPipePath(this.host) };
    }
    const target = new URL(`http://${this.host.replace(/^tcp:\/\//, "")}`);
    return { method, path, hostname: target.hostname, port: target.port };
  }
}

function hasSession(options: CreateOptions | ReconnectOptions): options is ReconnectOptions {
  return "session" in options;
}

function namedPipePath(endpoint: string): string {
  const suffix = endpoint
    .slice("npipe://".length)
    .replace(/^\/+\.\/pipe\//, "")
    .replace(/^\/+/, "");
  return `\\\\.\\pipe\\${suffix}`;
}

async function readAll(response: IncomingMessage): Promise<Buffer> {
  const chunks: Buffer[] = [];
  for await (const chunk of response) chunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk));
  return Buffer.concat(chunks);
}

function checkResponse(response: IncomingMessage, data: Buffer): void {
  const status = response.statusCode ?? 500;
  if (status < 400) return;
  let message = response.statusMessage ?? "request failed";
  try {
    message = (JSON.parse(data.toString("utf8")) as { message?: string }).message ?? message;
  } catch {
    if (data.length) message = data.toString("utf8");
  }
  throw new EngineError(`paddock Engine returned ${status}: ${message}`, status);
}

export const VERSION = "0.1.0";
