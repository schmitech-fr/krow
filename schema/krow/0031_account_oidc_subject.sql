-- krow 0031: a single sign-on account is the IdP's subject, not a handle derived from its claims.
--
-- Until now an OIDC account was found by its username, which is a *sanitised* preferred_username or
-- email: mutable at the provider, and lossy — `a.b+x` and `A.B x` both become `a.b-x`. Two people the
-- provider keeps apart could therefore sign in to one krow account and inherit its memberships
-- (audit SEC-18). `sub` is the one claim OIDC guarantees stable and unique within an issuer, so it is
-- what identifies the account from here on; the username stays what screens and the archive print.
--
-- Empty for local accounts and for OIDC accounts created before this migration. Those are bound on
-- their next sign-in, by the subject that signs in with their handle — the behaviour every sign-in had
-- until now, spent once and then closed. The partial index makes a subject unique without making the
-- empty value unique.
ALTER TABLE account ADD COLUMN oidc_subject TEXT NOT NULL DEFAULT '';

CREATE UNIQUE INDEX IF NOT EXISTS ux_account_oidc_subject ON account (oidc_subject) WHERE oidc_subject <> '';

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 31, unixepoch() * 1000);
