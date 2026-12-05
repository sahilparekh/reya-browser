// A throwaway certificate authority and server certificates, made with the openssl command at
// test time (undefined when it is missing).

import { execFileSync } from "node:child_process";
import { writeFileSync } from "node:fs";
import { join } from "node:path";

export interface Certs {
  /** The CA certificate (PEM file): what clients trust. */
  ca: string;
  /** The server certificate and key for 127.0.0.1 and localhost (PEM files). */
  cert: string;
  key: string;
  /** A second CA that signed nothing here. */
  otherCa: string;
  /** Signed by ca, for the name other.test only. */
  wrongCert: string;
  wrongKey: string;
}

const EXT = (san: string) => `subjectAltName=${san}
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=serverAuth
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid,issuer
`;

const EC = ["-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes"];

function openssl(args: string[]): void {
  execFileSync("openssl", args, { stdio: "ignore" });
}

export function hasOpenssl(): boolean {
  try {
    execFileSync("openssl", ["version"], { stdio: "ignore" });
    return true;
  } catch {
    return false;
  }
}

export function makeCerts(d: string): Certs | undefined {
  if (!hasOpenssl()) return undefined;
  const ca = (name: string) => {
    openssl(["req", "-x509", ...EC, "-keyout", join(d, name + ".key"), "-out", join(d, name + ".pem"), "-days", "2",
      "-subj", "/CN=Reya SDK test " + name, "-addext", "basicConstraints=critical,CA:TRUE", "-addext", "keyUsage=critical,keyCertSign,cRLSign"]);
    return join(d, name + ".pem");
  };
  const caPem = ca("ca");
  const other = ca("other");
  const leaf = (name: string, san: string): [string, string] => {
    const [key, csr, cert, ext] = [".key", ".csr", ".pem", ".cnf"].map((x) => join(d, name + x)) as [string, string, string, string];
    writeFileSync(ext, EXT(san));
    openssl(["req", ...EC, "-keyout", key, "-out", csr, "-subj", "/CN=" + name]);
    openssl(["x509", "-req", "-in", csr, "-CA", caPem, "-CAkey", join(d, "ca.key"), "-CAcreateserial", "-out", cert, "-days", "2", "-extfile", ext]);
    return [cert, key];
  };
  const [cert, key] = leaf("server", "IP:127.0.0.1,DNS:localhost");
  const [wrongCert, wrongKey] = leaf("wrong", "DNS:other.test");
  return { ca: caPem, cert, key, otherCa: other, wrongCert, wrongKey };
}
