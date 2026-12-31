"""Encryption for tokens at rest (Fernet: AES-128-CBC + HMAC-SHA256).

ALCHEMICA_ENCRYPTION_KEY holds one key, or several separated by commas. The first one
encrypts; all of them decrypt, so you can rotate: put a new key first, keep the old one until
every token has been refreshed (re-encrypted with the new key), then drop it.
"""

from __future__ import annotations

from cryptography.fernet import Fernet, InvalidToken, MultiFernet


class CipherError(Exception):
    pass


class Cipher:
    def __init__(self, keys: list[str]):
        if not keys:
            raise CipherError("No encryption key configured (ALCHEMICA_ENCRYPTION_KEY).")
        try:
            self._fernet = MultiFernet([Fernet(k.strip().encode()) for k in keys if k.strip()])
        except (ValueError, TypeError) as e:
            raise CipherError(f"ALCHEMICA_ENCRYPTION_KEY isn't a valid key ({e}). Generate one with `alchemica keygen`.") from e

    def encrypt(self, plaintext: str) -> str:
        return self._fernet.encrypt(plaintext.encode()).decode()

    def decrypt(self, ciphertext: str) -> str:
        try:
            return self._fernet.decrypt(ciphertext.encode()).decode()
        except InvalidToken as e:
            raise CipherError("A stored token can't be decrypted with the configured keys.") from e

    @staticmethod
    def generate_key() -> str:
        return Fernet.generate_key().decode()
