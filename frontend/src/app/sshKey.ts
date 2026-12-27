// A new SSH key is made here, in the browser, so that the server never sees its private half. crypto.subtle is only
// there with HTTPS; crypto.getRandomValues is always, and the rest is arithmetic of @noble/curves.

const text = (value: string) => new TextEncoder().encode(value);

function join(...parts: Uint8Array[]): Uint8Array {
  const all = new Uint8Array(parts.reduce((sum, part) => sum + part.length, 0));
  let at = 0;
  for (const part of parts) {
    all.set(part, at);
    at += part.length;
  }
  return all;
}

const uint32 = (n: number) => new Uint8Array([n >>> 24, n >>> 16, n >>> 8, n]);

// field is a string of the SSH protocol: its length, then its bytes.
const field = (value: string | Uint8Array) => {
  const bytes = typeof value === "string" ? text(value) : value;
  return join(uint32(bytes.length), bytes);
};

const base64 = (bytes: Uint8Array) => btoa(String.fromCharCode(...bytes));

export type NewSSHKey = {
  publicKey: string;
  // The private key as ssh reads it from a file, with the name as its comment.
  privateFile: (name: string) => string;
};

// PartMissing says that a file of the console did not load.
export class PartMissing extends Error {}

// makeSSHKey makes an Ed25519 key.
export async function makeSSHKey(): Promise<NewSSHKey> {
  const { ed25519 } = await import("@noble/curves/ed25519.js").catch(() => {
    throw new PartMissing();
  });
  const seed = crypto.getRandomValues(new Uint8Array(32));
  const point = ed25519.getPublicKey(seed);
  const publicBlob = join(field("ssh-ed25519"), field(point));
  return {
    publicKey: `ssh-ed25519 ${base64(publicBlob)}`,
    // The format is in PROTOCOL.key of OpenSSH.
    privateFile: (name) => {
      const check = crypto.getRandomValues(new Uint8Array(4)); // twice the same, to tell a wrong passphrase
      const secret = join(check, check, publicBlob, field(join(seed, point)), field(name));
      const padding = Uint8Array.from({ length: (8 - (secret.length % 8)) % 8 }, (_, i) => i + 1);
      const file = join(
        text("openssh-key-v1\0"),
        field("none"), // cipher
        field("none"), // key derivation
        field(""), // its options
        uint32(1), // keys in the file
        field(publicBlob),
        field(join(secret, padding)),
      );
      const lines = base64(file).match(/.{1,70}/g) ?? [];
      return `-----BEGIN OPENSSH PRIVATE KEY-----\n${lines.join("\n")}\n-----END OPENSSH PRIVATE KEY-----\n`;
    },
  };
}

// As the API finds a key in a line: options may come before it, and a comment after.
const keyInLine = /(?:^|\s)((?:ssh-|ecdsa-|sk-)\S+)\s+(AAAA[A-Za-z0-9+/]*={0,2})(?:\s+(.*))?$/;

// isPublicKey says whether a line is a public key and nothing that could be more than that.
function isPublicKey(line: string): boolean {
  const [, type, blob, comment = ""] = keyInLine.exec(line) ?? [];
  if (!type || /[A-Za-z0-9+/=]{40}/.test(comment)) {
    return false;
  }
  let bytes: string;
  try {
    bytes = atob(blob);
  } catch {
    return false;
  }
  // The key is strings of the SSH protocol, of which the first is its type. Only a certificate has more than strings.
  const fields: string[] = [];
  for (let at = 0; at < bytes.length; ) {
    const [a, b, c, d] = [0, 1, 2, 3].map((i) => bytes.charCodeAt(at + i));
    const end = at + 4 + a * 2 ** 24 + b * 2 ** 16 + c * 2 ** 8 + d;
    if (!(end <= bytes.length)) {
      return false;
    }
    fields.push(bytes.slice(at + 4, end));
    if (type.includes("-cert-")) {
      break;
    }
    at = end;
  }
  return fields[0] === type;
}

// publicKeyProblem says why what was typed must not be sent: only public keys may leave the browser, and a private one
// does not always say that it is one. It takes what the API takes: a key a line, or one key that a terminal wrapped.
export function publicKeyProblem(typed: string): { private: boolean; line: number } | undefined {
  const lines = typed.replace(/^\ufeff/, "").split(/\r\n|\r|\n/).map((line) => line.trim());
  const used = lines.filter((line) => line !== "" && !line.startsWith("#"));
  const wrapped = used.filter((line) => /(^|\s)(ssh-|ecdsa-|sk-)\S+\s+AAAA/.test(line)).length === 1 && isPublicKey(used.join(""));
  if (wrapped || used.every(isPublicKey)) {
    return undefined;
  }
  return {
    private: /PRIVATE KEY|PuTTY-User-Key|Private-Lines|b3BlbnNzaC1rZXktdjE/i.test(typed),
    line: lines.findIndex((line) => line !== "" && !line.startsWith("#") && !isPublicKey(line)) + 1,
  };
}
