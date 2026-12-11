// Package schema embeds the SQL migrations so the binary carries its own schema.
//
// A distroless image has no shell and no way to ship loose .sql files usefully; a
// single binary that knows how to create its own database is also what makes the
// "no Postgres, no Redis" promise real rather than aspirational.
package schema

import "embed"

// Meta holds the migrations applied to meta.db. Two components, applied in the
// order listed by MetaMigrations: "archive" is shared with KubeCron, "krow" is not.
//
//go:embed archive/0001_init.sql archive/0002_git_revision.sql archive/0003_observed_workload_kind.sql archive/0004_external_run_link.sql archive/0005_launched_by.sql archive/0006_execution_step.sql krow/0001_init.sql krow/0002_provenance.sql krow/0003_galaxy_manager.sql krow/0004_identity.sql krow/0005_machine_credential.sql krow/0006_notifications.sql krow/0007_default_organisation.sql krow/0008_https_egress.sql krow/0009_inventory.sql krow/0010_vault_credential.sql krow/0011_contributions.sql krow/0012_host_results.sql krow/0013_managed_by.sql krow/0014_organisation_network_policies.sql krow/0015_credential_host_patterns.sql krow/0016_definition_trigger.sql krow/0017_inventory_object.sql krow/0018_project_known_hosts.sql krow/0019_git_known_hosts.sql krow/0020_forge_connection.sql krow/0021_organisation_cache_claim.sql krow/0022_trigger_actions.sql krow/0023_project_ref_kind.sql krow/0024_drop_forge_connection.sql krow/0025_drop_runner_trigger.sql krow/0026_library_managed_by.sql krow/0027_definition_git_ref_kind.sql krow/0028_drop_unused.sql krow/0029_drop_organisation_settings.sql krow/0030_activity.sql krow/0031_account_oidc_subject.sql krow/0033_adopt_definitions.sql krow/0034_definition_tags.sql krow/0035_follow_repository.sql krow/0036_parameter_hidden.sql krow/0037_definition_placement.sql krow/0038_rehome_inventories.sql krow/0039_inventory_source.sql
var Meta embed.FS

// Shard holds the schema applied to each new per-day log file.
//
//go:embed archive/shard_0001_init.sql
var Shard embed.FS

// MetaMigrations lists the meta.db migration files in apply order. Explicit rather
// than a directory walk: apply order is a correctness property and must not depend
// on how the filesystem sorts names.
//
// Within a component the order is the version order, and sqlitex.Migrate skips the
// versions already recorded in schema_migration — so appending a file here is the whole
// of adding a migration, and a migration need not be idempotent to be safe to ship.
var MetaMigrations = []string{
	"archive/0001_init.sql",
	"archive/0002_git_revision.sql",
	"archive/0003_observed_workload_kind.sql",
	"archive/0004_external_run_link.sql",
	"archive/0005_launched_by.sql",
	"archive/0006_execution_step.sql",
	"krow/0001_init.sql",
	"krow/0002_provenance.sql",
	"krow/0003_galaxy_manager.sql",
	"krow/0004_identity.sql",
	"krow/0005_machine_credential.sql",
	"krow/0006_notifications.sql",
	"krow/0007_default_organisation.sql",
	"krow/0008_https_egress.sql",
	"krow/0009_inventory.sql",
	"krow/0010_vault_credential.sql",
	"krow/0011_contributions.sql",
	"krow/0012_host_results.sql",
	"krow/0013_managed_by.sql",
	"krow/0014_organisation_network_policies.sql",
	"krow/0015_credential_host_patterns.sql",
	"krow/0016_definition_trigger.sql",
	"krow/0017_inventory_object.sql",
	"krow/0018_project_known_hosts.sql",
	"krow/0019_git_known_hosts.sql",
	"krow/0020_forge_connection.sql",
	"krow/0021_organisation_cache_claim.sql",
	"krow/0022_trigger_actions.sql",
	"krow/0023_project_ref_kind.sql",
	"krow/0024_drop_forge_connection.sql",
	"krow/0025_drop_runner_trigger.sql",
	"krow/0026_library_managed_by.sql",
	"krow/0027_definition_git_ref_kind.sql",
	"krow/0028_drop_unused.sql",
	"krow/0029_drop_organisation_settings.sql",
	"krow/0030_activity.sql",
	"krow/0031_account_oidc_subject.sql",
	"krow/0033_adopt_definitions.sql",
	"krow/0034_definition_tags.sql",
	"krow/0035_follow_repository.sql",
	"krow/0036_parameter_hidden.sql",
	"krow/0037_definition_placement.sql",
	"krow/0038_rehome_inventories.sql",
	"krow/0039_inventory_source.sql",
}

// ShardMigrations lists the per-shard migration files in apply order.
var ShardMigrations = []string{
	"archive/shard_0001_init.sql",
}
