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

// makeSSHKey makes an Ed25519 key.
export async function makeSSHKey(): Promise<NewSSHKey> {
  const { ed25519 } = await import("@noble/curves/ed25519.js");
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

// isPrivateKey says whether somebody pasted a private key where a public one goes. It must not be sent.
export const isPrivateKey = (typed: string) => /PRIVATE KEY/i.test(typed);
