// Secret placeholders. Agents never handle secret values: a tool argument that accepts a secret
// (fill values, act text, a session's proxy login) takes a placeholder naming it, and the service
// types the real value from its vault, only on sites the secret allows, masking it in everything
// it returns. These helpers build placeholders; they never accept or see a value. Providing values
// is the operator's job (`reya-browser secret add`) and is not part of this client.

import { ReyaError } from "./errors.js";

const NAME = /^[A-Z][A-Z0-9_]{1,63}$/;

function check(name: string): string {
  if (typeof name !== "string" || !NAME.test(name)) {
    // The argument is not echoed: a caller who passed a value by mistake must not see it logged.
    throw new ReyaError(
      "SECRET_PLACEHOLDER_INVALID",
      "a secret name is 2-64 characters of A-Z, 0-9 and _, starting with a letter",
      "Pass the secret's name, such as ACME_PASSWORD, never its value.",
    );
  }
  return name;
}

/**
 * The placeholder `<secret>NAME</secret>` for a vault secret. `field` picks the username or
 * password of a secret that holds both (a basic-auth secret).
 */
export function secretRef(name: string, field?: "username" | "password"): string {
  check(name);
  if (field === undefined) return `<secret>${name}</secret>`;
  if (field !== "username" && field !== "password") {
    throw new ReyaError("SECRET_PLACEHOLDER_INVALID", "a secret placeholder field must be username or password");
  }
  return `<secret>${name}.${field}</secret>`;
}

/** The placeholder `<totp>NAME</totp>`: the current one-time code of a TOTP secret. */
export function totpRef(name: string): string {
  return `<totp>${check(name)}</totp>`;
}
