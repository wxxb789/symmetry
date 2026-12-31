import { generateKeyPairSync } from "node:crypto";
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { mintCertificateAuthority, mintServerCertificate } from "../.harness/lib/tls-certs.ts";
import { ENTRA_HOST } from "./config.ts";

const CA_BUNDLE_NAME = "ca-certificates.crt";

/**
 * Mints one throwaway root CA, one leaf certificate for the pinned Entra host, and one
 * RS256 signing key plus its public JWK. Files are written once per run into `directory`;
 * the combined CA bundle always includes the host image's own roots so nothing else loses trust.
 */
export async function ensureE2eCerts(directory: string, baseCaBundle: string): Promise<void> {
  mkdirSync(directory, { recursive: true });

  const caCertificatePath = join(directory, "ca.crt");
  const certificatePath = join(directory, "leaf.crt");
  const signingKeyPath = join(directory, "signing.key");
  const jwksPath = join(directory, "jwks.json");
  const caBundlePath = join(directory, CA_BUNDLE_NAME);
  const signingKeyId = "e2e-signing-key";

  if (!existsSync(caCertificatePath) || !existsSync(certificatePath)) {
    const authority = await mintCertificateAuthority(directory, "ca");
    await mintServerCertificate(directory, "leaf", authority, [ENTRA_HOST, "localhost", "127.0.0.1"]);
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
