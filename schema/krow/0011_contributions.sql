-- krow schema, component "krow", version 11: runtime options and credential bindings.
--
-- Two new children of `definition`, no CHECK to widen and no existing table to rebuild — so this is
-- plain DDL, the cheap kind. Compare 0003, 0005 and 0010, which each paid the full rebuild ceremony
-- for adding one string to an enum.
--
-- Both are part of the spec and therefore of its hash, so both have to round-trip exactly or
-- hash(spec as saved) stops equalling hash(spec as read back) — the phantom-drift bug
-- schema/krow/0002_provenance.sql exists to have fixed once. TestSpecHashSurvivesStorage is what
-- keeps this honest.
--
-- ---------------------------------------------------------------------------
-- definition_option: the runtime's own flags, frozen into the definition.
--
-- Ansible's --limit, --tags, --check; whatever a future descriptor declares. Keyed by the
-- contribution name, which is a catalog key rather than something the author invents — a value here
-- naming an option the selected runtime does not declare is refused at save (ui.checkOptions), and a
-- row that predates a catalog edit is refused at apply rather than silently dropped.
--
-- No `ordinal`. Unlike env and argv these are a *set* keyed by name: the emitter iterates the
-- descriptor's contributions and looks values up, so nothing here depends on the order they were
-- written in. Ordering them would be storing something no reader uses, and the form's own ordering is
-- the descriptor's.
--
-- A value asked for at launch is deliberately absent from this table. It applies to one run, reaches
-- the pod as an annotation and is read back from there by the archive; storing it would put a
-- one-off decision into the definition's hash and make a manual run read as an edit.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS definition_option (
    definition_id TEXT NOT NULL,
    -- The contribution's name, e.g. 'limit'.
    name          TEXT NOT NULL,
    value         TEXT NOT NULL,
    PRIMARY KEY (definition_id, name),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- ---------------------------------------------------------------------------
-- definition_credential: a library credential bound to a wiring the runtime declares.
--
-- Distinct from definition_secret_ref, and the distinction is the point of the feature. A secret ref
-- is "put this key at this path I chose"; a binding is "this is the machine credential", and where it
-- lands is the runtime's business. That is why there is no mount_path column and no key column here:
-- neither is the author's to choose.
--
-- secret_name is written by ui.LibraryResolver and by nothing else — the same rule as
-- definition_secret_ref.secret_name, which is what makes "krow mounts only Secrets it created"
-- checkable rather than asserted. There is no form field that reaches it.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS definition_credential (
    definition_id TEXT NOT NULL,
    -- The runtime contribution this fills, e.g. 'machine-identity'. One credential per contribution,
    -- which the primary key enforces: a runtime asks for one SSH identity, not a list.
    contribution  TEXT NOT NULL,
    -- The credential's name in the library. A name and not an id, for the reason
    -- definition_secret_ref gives: a name is what the user sees, and it is what an error message has
    -- to be able to say.
    credential_ref TEXT NOT NULL,
    -- The Secret the credential resolved to at save time. Derived, never submitted.
    secret_name   TEXT NOT NULL,
    PRIMARY KEY (definition_id, contribution),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- The key NAMES the bound credential declared, as of the save.
--
-- Never values — this is the same shape as credential_key and for the same reason. Copied into the
-- definition rather than read from the library at emit time, because the emitter is pure and cannot
-- see the library, and because a key added to a credential must not silently change what an existing
-- job mounts. Which keys are present is what decides whether a conditional wiring renders at all: an
-- absent known_hosts is the difference between a working play and "Host key verification failed"
-- against every host.
--
-- ordinal, because this one *is* a list: it round-trips into the spec, and the spec hash would
-- disagree with itself if the order came back different.
CREATE TABLE IF NOT EXISTS definition_credential_key (
    definition_id TEXT    NOT NULL,
    contribution  TEXT    NOT NULL,
    ordinal       INTEGER NOT NULL,
    key_name      TEXT    NOT NULL,
    PRIMARY KEY (definition_id, contribution, ordinal),
    FOREIGN KEY (definition_id) REFERENCES definition (id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 11, unixepoch() * 1000);
