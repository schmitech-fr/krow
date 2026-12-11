-- krow schema, component "krow", version 7: every resource belongs to an organisation.
--
-- Migration 0004 declared organisation_id on definition, credential and project, and nothing ever
-- wrote it: the column defaulted to '' and every row was unowned for ever. Ownership is now written
-- on create and enforced on read, which left one thing unfinished — the rows that already exist, and
-- the meaning of ''.
--
-- This migration ends '' as a state that describes real data. It creates one organisation and assigns
-- everything unowned to it, so that "which organisation owns this" has an answer for every row rather
-- than a hole that the scope filter had to be lenient about.
--
-- **The id is fixed rather than a ULID, and that is the point of doing this in SQL at all.** Every other
-- id in this schema is a ULID minted at runtime, which a migration cannot know. A well-known id means
-- the UPDATE below can name it, the startup seed can find it again without a lookup by name, and a
-- second install of the chart against the same volume cannot end up with two "default" organisations
-- racing to own the same rows. The cost is one row whose id does not look like its neighbours; the
-- comment on the table says why.
--
-- No CHECK constraint forbidding '' afterwards, and that is a considered omission rather than laziness.
-- Adding one means rebuilding all three tables — see sqlitex.RebuildMarker and the note in docs/DESIGN.md
-- about DROP TABLE cascading through foreign keys with the definition's four child tables attached —
-- for a property the write paths hold: the forms require an organisation, ui.Server.mayAssign refuses one
-- the caller is not in, and where nothing *could* be named — authentication off, no picker, no field in
-- the POST — ui.Server.ownerOf substitutes this row rather than ''.
--
-- That last clause was aspirational when this migration was written and false in the code for a month: the
-- create paths wrote '' whenever the organisation list came back empty, which included the case where the
-- read had simply failed. It is true as of 2026-08-03, and the tests that hold it are
-- ui.TestATransientOrganisationListFailureDoesNotDowngradeOwnership,
-- ui.TestWithNoIdentityModelTheDefaultOrganisationOwnsWhatIsCreated and
-- ui.TestEveryCreatePathResolvesTheOwner. Worth recording rather than quietly correcting: a comment that
-- describes an intention as a property is how the gap survived being read several times.
--
-- What catches a bug that reintroduces '' is still not a constraint but visibility: an administrator's
-- scope is unrestricted so a stray row is never hidden from them, and the Repositories and Credentials
-- screens count unassigned entries out loud.

-- ---------------------------------------------------------------------------
-- The default organisation.
--
-- Named "default" because that is what it is, and because the name is a DNS label that appears in URLs
-- and in emitted label values — see the organisation table's own comment in 0004.
--
-- INSERT OR IGNORE, not INSERT: an install that already created an organisation called "default" by
-- hand keeps theirs, and this migration then assigns the unowned rows to *that* one below. Failing here
-- would be refusing to migrate over a name collision that costs nothing.
-- ---------------------------------------------------------------------------
INSERT OR IGNORE INTO organisation (id, name, display_name, description, created_at, updated_at)
VALUES (
    'org00000000000000000000DEF',
    'default',
    'Default',
    'Created when organisations became mandatory. Everything that predated them lives here; move what belongs elsewhere, and delete this once nothing does.',
    unixepoch() * 1000,
    unixepoch() * 1000
);

-- ---------------------------------------------------------------------------
-- Everything unowned joins it.
--
-- Keyed on the *name* rather than on the literal id, so that the hand-created case above is honoured:
-- if an organisation called "default" already existed, its id is what these rows get.
--
-- Only rows with '' are touched. A row already owned by an organisation is left exactly as it is —
-- this migration hands out a home to the homeless, it does not reorganise anybody.
-- ---------------------------------------------------------------------------
UPDATE definition
SET organisation_id = (SELECT id FROM organisation WHERE name = 'default')
WHERE organisation_id = '';

UPDATE credential
SET organisation_id = (SELECT id FROM organisation WHERE name = 'default')
WHERE organisation_id = '';

UPDATE project
SET organisation_id = (SELECT id FROM organisation WHERE name = 'default')
WHERE organisation_id = '';

-- ---------------------------------------------------------------------------
-- Every existing account becomes a member, as an administrator of it.
--
-- Without this the migration would be a lockout: the rows all move into an organisation nobody belongs
-- to, and the next sign-in shows an empty product. A global admin would still see everything — their
-- scope is unrestricted — but an author or an operator would find their own work gone.
--
-- Admin *within* the organisation rather than mirroring the global role, because this organisation is
-- the one that inherited everything: whoever was using this install was already able to author and run
-- all of it, and the effective role is Stronger(global, in-org) so nobody loses anything either way.
-- ---------------------------------------------------------------------------
INSERT OR IGNORE INTO membership (account_id, organisation_id, role, created_at)
SELECT a.id, (SELECT id FROM organisation WHERE name = 'default'), 'admin', unixepoch() * 1000
FROM account a;

INSERT OR IGNORE INTO schema_migration (component, version, applied_at)
VALUES ('krow', 7, unixepoch() * 1000);
