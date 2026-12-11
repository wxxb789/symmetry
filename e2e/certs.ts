import { execFileSync } from "node:child_process";
import { generateKeyPairSync } from "node:crypto";
import { existsSync, mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { ENTRA_HOST } from "./config.ts";

const CA_BUNDLE_NAME = "ca-certificates.crt";

function openssl(args: readonly string[]): void {
  try {
    execFileSync("openssl", [...args], { stdio: ["ignore", "pipe", "pipe"] });
  } catch (error) {
    const stderr = error instanceof Error && "stderr" in error && Buffer.isBuffer(error.stderr) ? error.stderr : undefined;
    const detail = stderr === undefined ? String(error) : stderr.toString("utf8").trim();
    throw new Error(`openssl ${args.join(" ")} failed: ${detail}`);
  }
}

function assertTooling(): void {
  try {
    execFileSync("openssl", ["version"], { stdio: ["ignore", "pipe", "ignore"] });
  } catch (error) {
    throw new Error(`the E2E harness needs the openssl CLI on PATH to mint ephemeral TLS material: ${String(error)}`);
  }
}

/**
 * Mints one throwaway root CA, one leaf certificate for the pinned Entra host, and one
 * RS256 signing key plus its public JWK. Files are written once per run into `directory`;
 * the combined CA bundle always includes the host image's own roots so nothing else loses trust.
 */
export function ensureE2eCerts(directory: string, baseCaBundle: string): void {
  assertTooling();
  mkdirSync(directory, { recursive: true });

  const caCertificatePath = join(directory, "ca.crt");
  const caKeyPath = join(directory, "ca.key");
  const certificatePath = join(directory, "leaf.crt");
  const certificateKeyPath = join(directory, "leaf.key");
  const signingKeyPath = join(directory, "signing.key");
  const jwksPath = join(directory, "jwks.json");
  const caBundlePath = join(directory, CA_BUNDLE_NAME);
  const signingKeyId = "e2e-signing-key";

  if (!existsSync(caCertificatePath) || !existsSync(certificatePath)) {
    openssl([
      "req",
      "-x509",
      "-newkey",
      "rsa:2048",
      "-nodes",
      "-keyout",
      caKeyPath,
      "-out",
      caCertificatePath,
      "-days",
      "2",
      "-sha256",
      "-subj",
      "/CN=Symmetry E2E Root CA",
      "-addext",
      "basicConstraints=critical,CA:TRUE",
      "-addext",
      "keyUsage=critical,keyCertSign,cRLSign",
    ]);

    const extensionsPath = join(directory, "leaf.ext");
    writeFileSync(
      extensionsPath,
      [
        "basicConstraints=critical,CA:FALSE",
        "keyUsage=critical,digitalSignature,keyEncipherment",
        "extendedKeyUsage=serverAuth",
        `subjectAltName=DNS:${ENTRA_HOST},DNS:localhost,IP:127.0.0.1`,
        "",
      ].join("\n"),
    );
    const requestPath = join(directory, "leaf.csr");
    openssl(["genpkey", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2048", "-out", certificateKeyPath]);
    openssl(["req", "-new", "-key", certificateKeyPath, "-out", requestPath, "-subj", `/CN=${ENTRA_HOST}`]);
    openssl([
      "x509",
      "-req",
      "-in",
      requestPath,
      "-CA",
      caCertificatePath,
      "-CAkey",
      caKeyPath,
      "-CAcreateserial",
      "-out",
      certificatePath,
      "-days",
      "2",
      "-sha256",
      "-extfile",
      extensionsPath,
    ]);
    rmSync(requestPath, { force: true });
    rmSync(extensionsPath, { force: true });
  }

  if (!existsSync(signingKeyPath) || !existsSync(jwksPath)) {
    const { privateKey, publicKey } = generateKeyPairSync("rsa", { modulusLength: 2048 });
    writeFileSync(signingKeyPath, privateKey.export({ type: "pkcs8", format: "pem" }));
    const jwk = publicKey.export({ format: "jwk" });
    if (typeof jwk.n !== "string" || typeof jwk.e !== "string") {
      throw new Error("generated RSA public key has no JWK modulus/exponent");
    }
    writeFileSync(
      jwksPath,
      JSON.stringify(
        {
          keys: [
            {
              kty: "RSA",
              use: "sig",
              alg: "RS256",
              kid: signingKeyId,
              n: jwk.n,
              e: jwk.e,
            },
          ],
        },
        null,
        2,
      ),
    );
  }

  const caCertificate = readFileSync(caCertificatePath, "utf8");
  writeFileSync(caBundlePath, `${baseCaBundle.trimEnd()}\n${caCertificate}`);
}
