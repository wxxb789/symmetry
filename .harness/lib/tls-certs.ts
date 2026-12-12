import { execFileSync } from "node:child_process";
import { mkdirSync, writeFileSync } from "node:fs";
import path from "node:path";

export interface CertificateAuthority {
  cert: string;
  key: string;
}

export interface ServerCertificate {
  cert: string;
  key: string;
}

function openssl(args: readonly string[]): void {
  try {
    execFileSync("openssl", [...args], { stdio: ["ignore", "pipe", "pipe"] });
  } catch (error) {
    const stderr =
      error instanceof Error && "stderr" in error && Buffer.isBuffer(error.stderr)
        ? error.stderr.toString("utf8").trim()
        : String(error);
    throw new Error(`openssl ${args[0] ?? ""} failed: ${stderr}`);
  }
}

export function assertOpenssl(): void {
  try {
    execFileSync("openssl", ["version"], { stdio: ["ignore", "pipe", "ignore"] });
  } catch {
    throw new Error("the PostgreSQL TLS check needs the openssl CLI on PATH to mint ephemeral certificates");
  }
}

export function mintCertificateAuthority(directory: string, name: string): CertificateAuthority {
  mkdirSync(directory, { recursive: true });
  const cert = path.join(directory, `${name}.crt`);
  const key = path.join(directory, `${name}.key`);

  openssl([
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

export function mintServerCertificate(
  directory: string,
  name: string,
  authority: CertificateAuthority,
  hostnames: readonly string[],
): ServerCertificate {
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
      `subjectAltName=${hostnames.map((host) => `DNS:${host}`).join(",")}`,
      "",
    ].join("\n"),
  );

  openssl(["genpkey", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2048", "-out", key]);
  openssl(["req", "-new", "-key", key, "-out", request, "-subj", `/CN=${hostnames[0] ?? name}`]);
  openssl([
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

  return { cert, key };
}
