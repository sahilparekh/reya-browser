"""A throwaway certificate authority and a server certificate for 127.0.0.1 and localhost,
made with the openssl command at test time (None when it is missing)."""

from __future__ import annotations

import os
import shutil
import subprocess
from typing import NamedTuple, Optional


class Certs(NamedTuple):
    ca: str  # the CA certificate (PEM): what clients trust
    cert: str  # the server certificate (PEM)
    key: str  # the server key (PEM)
    other_ca: str  # a second CA that signed nothing here
    wrong_cert: str  # signed by ca, for the name other.test only
    wrong_key: str


_EXT = """subjectAltName={san}
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=serverAuth
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid,issuer
"""


def _ca(openssl: str, d: str, name: str) -> str:
    subprocess.run(
        [openssl, "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes",
         "-keyout", os.path.join(d, name + ".key"), "-out", os.path.join(d, name + ".pem"), "-days", "2",
         "-subj", "/CN=Reya SDK test " + name, "-addext", "basicConstraints=critical,CA:TRUE",
         "-addext", "keyUsage=critical,keyCertSign,cRLSign"],
        check=True, capture_output=True,
    )
    return os.path.join(d, name + ".pem")


def make_certs(d: str) -> Optional[Certs]:
    openssl = shutil.which("openssl")
    if not openssl:
        return None
    ca = _ca(openssl, d, "ca")
    other = _ca(openssl, d, "other")

    def leaf(name: str, san: str) -> "tuple[str, str]":
        key, csr, cert, ext = (os.path.join(d, name + x) for x in (".key", ".csr", ".pem", ".cnf"))
        with open(ext, "w") as f:
            f.write(_EXT.format(san=san))
        subprocess.run([openssl, "req", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes",
                        "-keyout", key, "-out", csr, "-subj", "/CN=" + name], check=True, capture_output=True)
        subprocess.run([openssl, "x509", "-req", "-in", csr, "-CA", ca, "-CAkey", os.path.join(d, "ca.key"),
                        "-CAcreateserial", "-out", cert, "-days", "2", "-extfile", ext], check=True, capture_output=True)
        return cert, key

    cert, key = leaf("server", "IP:127.0.0.1,DNS:localhost")
    wcert, wkey = leaf("wrong", "DNS:other.test")
    return Certs(ca, cert, key, other, wcert, wkey)
