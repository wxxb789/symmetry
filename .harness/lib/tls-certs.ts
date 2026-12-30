import { mkdirSync, rmSync, writeFileSync } from "node:fs";
import { isIP } from "node:net";
import path from "node:path";
import { assertOk, runProcess } from "./process.ts";

export interface CertificateAuthority {
  cert: string;
  key: string;
}

export interface ServerCertificate {
  cert: string;
  key: string;
}

async function openssl(args: readonly string[]): Promise<void> {
  assertOk(await runProcess("openssl", args, { timeoutMs: 60_000 }), "openssl");
}

export async function mintCertificateAuthority(directory: string, name: string): Promise<CertificateAuthority> {
  mkdirSync(directory, { recursive: true });
  const cert = path.join(directory, `${name}.crt`);
  const key = path.join(directory, `${name}.key`);

  await openssl([
    "req",
    "-x509",
    "-newkey",
    "rsa:2048",
    "-nodes",
    "-keyout",
    key,
    "-out",
    cert,
    "-days",
    "2",
    "-sha256",
    "-subj",
    `/CN=${name}`,
    "-addext",
    "basicConstraints=critical,CA:TRUE",
    "-addext",
    "keyUsage=critical,keyCertSign,cRLSign",
  ]);

  return { cert, key };
}

/** `hosts` become the subjectAltName entries (DNS or IP); the first is also the subject CN. */
export async function mintServerCertificate(
  directory: string,
  name: string,
  authority: CertificateAuthority,
  hosts: readonly string[],
): Promise<ServerCertificate> {
  mkdirSync(directory, { recursive: true });
  const cert = path.join(directory, `${name}.crt`);
  const key = path.join(directory, `${name}.key`);
  const request = path.join(directory, `${name}.csr`);
  const extensions = path.join(directory, `${name}.ext`);

  writeFileSync(
    extensions,
    [
      "basicConstraints=critical,CA:FALSE",
      "keyUsage=critical,digitalSignature,keyEncipherment",
      "extendedKeyUsage=serverAuth",
      `subjectAltName=${hosts.map((host) => `${isIP(host) === 0 ? "DNS" : "IP"}:${host}`).join(",")}`,
      "",
    ].join("\n"),
  );

  await openssl(["genpkey", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2048", "-out", key]);
  await openssl(["req", "-new", "-key", key, "-out", request, "-subj", `/CN=${hosts[0] ?? name}`]);
  await openssl([
    "x509",
    "-req",
    "-in",
    request,
    "-CA",
    authority.cert,
    "-CAkey",
    authority.key,
    "-CAcreateserial",
    "-out",
    cert,
    "-days",
    "2",
    "-sha256",
    "-extfile",
    extensions,
  ]);
  rmSync(request, { force: true });
  rmSync(extensions, { force: true });

  return { cert, key };
}
