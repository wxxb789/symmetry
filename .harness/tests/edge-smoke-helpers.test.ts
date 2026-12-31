import assert from "node:assert/strict";
import { test } from "bun:test";
import {
  composeArguments,
  edgeConfigurationErrors,
  parseHttpWire,
  phoenixAuthSubprotocol,
  SECURITY_HEADERS,
  stackEnvText,
  websocketAccept,
  websocketHandshake,
} from "../lib/traefik-edge.ts";

test("HTTP responses are read by length, by chunks or as a bare upgrade, never partially", () => {
  const parse = (wire: string) => {
    const response = parseHttpWire(Buffer.from(wire));
    return [response.status, response.body.toString()];
  };
  assert.deepEqual(parse("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nokEXTRA"), [200, "ok"]);
  assert.deepEqual(parse("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n6\r\n world\r\n0\r\n\r\n"), [200, "hello world"]);
  assert.deepEqual(parse("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\r\n"), [101, ""]);
  assert.throws(() => parse("HTTP/1.1 200 OK\r\n"), /incomplete HTTP response/);
  assert.throws(() => parse("garbage\r\n\r\n"), /unrecognized HTTP status line/);
});

test("the WebSocket handshake follows RFC 6455 and carries the token only as an unpadded subprotocol", () => {
  // The RFC 6455 section 1.3 example.
  assert.equal(websocketAccept("dGhlIHNhbXBsZSBub25jZQ=="), "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=");
  const token = "sym_inst_ab";
  const { request, key } = websocketHandshake("/socket/websocket", "host", token);
  const protocol = phoenixAuthSubprotocol(token);
  assert.equal(request, [
    "GET /socket/websocket HTTP/1.1", "Host: host", "Upgrade: websocket", "Connection: Upgrade",
    `Sec-WebSocket-Key: ${key}`, "Sec-WebSocket-Version: 13", `Sec-WebSocket-Protocol: ${protocol}`, "", "",
  ].join("\r\n"));
  assert.equal(Buffer.from(key, "base64").length, 16);
  assert.doesNotMatch(protocol, /=/);
  assert.equal(Buffer.from(protocol.split(".").at(-1)!, "base64").toString(), token);
  assert.doesNotMatch(websocketHandshake("/", "host").request, /Sec-WebSocket-Protocol/);
});

test("the smoke stack inputs are deterministic, complete and free of placeholders", () => {
  assert.deepEqual(composeArguments("p", ["a.yaml", "b.yaml"], ".env", ["up", "-d"]), [
    "compose", "--project-name", "p", "--file", "a.yaml", "--file", "b.yaml", "--env-file", ".env", "up", "-d",
  ]);
  const env = stackEnvText({
    controlImage: "image", host: "h.test", origin: "https://h.test", certFile: "crt", keyFile: "key", acmeDir: "acme",
    httpPort: 1, httpsPort: 2, bindPort: 3, trustedProxies: "10.0.0.5/32", subnet: "10.0.0.0/24", tlsMode: "custom-cert",
  });
  for (const key of [
    "PHX_HOST", "SECRET_KEY_BASE", "SYMMETRY_PUBLIC_ORIGIN", "ENTRA_TENANT_ID", "ENTRA_CLIENT_ID",
    "SYMMETRY_CLOAK_PRIMARY_KEY_ID", "SYMMETRY_CLOAK_PRIMARY_KEY", "SYMMETRY_WEBHOOK_TRUSTED_PROXIES",
  ]) {
    assert.match(env, new RegExp(`^${key}=.+$`, "m"));
  }
  assert.doesNotMatch(env, /change-me|example\./);
  assert.equal(Buffer.from(/^SYMMETRY_CLOAK_PRIMARY_KEY=(.+)$/m.exec(env)![1]!, "base64").length, 32);
});

test("only Traefik error lines fail the edge, colored or JSON", () => {
  const transcript = [
    "2026-12-12T00:00:00Z INF Starting provider *file.Provider",
    "2026-12-12T00:00:01Z WRN post-quantum warning",
    "2026-12-12T00:00:02Z ERR error while parsing rule",
    "\x1b[90m2026-12-12T00:00:03Z\x1b[0m \x1b[31mERR\x1b[0m colored",
    "level=error msg=x",
    '{"level":"error","message":"json"}',
  ].join("\n");
  assert.deepEqual(edgeConfigurationErrors(transcript), [
    "2026-12-12T00:00:02Z ERR error while parsing rule",
    "2026-12-12T00:00:03Z ERR colored",
    "level=error msg=x",
    '{"level":"error","message":"json"}',
  ]);
});

test("the expected security headers are fixed", () => {
  assert.deepEqual(SECURITY_HEADERS, {
    "strict-transport-security": "max-age=63072000; includeSubDomains",
    "x-content-type-options": "nosniff",
    "x-frame-options": "DENY",
    "referrer-policy": "strict-origin-when-cross-origin",
  });
});
