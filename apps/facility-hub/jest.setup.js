// Jest 27's environments do not expose the Web Crypto API that browsers and Node have:
// the app draws its random values from crypto.getRandomValues.
if (!globalThis.crypto?.getRandomValues) {
    globalThis.crypto = require('crypto').webcrypto
}
// Nor, in jsdom, TextEncoder. Its bytes are copied into jsdom's own Uint8Array, the one
// the @noble packages check for.
if (!globalThis.TextEncoder) {
    const { TextEncoder } = require('util')
    globalThis.TextEncoder = class {
        encode(s) {
            return new Uint8Array(new TextEncoder().encode(s))
        }
    }
}
