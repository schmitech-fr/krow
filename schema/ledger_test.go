package schema

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Every meta.db migration records itself in schema_migration, with its own component and version.
//
// sqlitex.Migrate skips a file by reading that ledger, so a file that forgets the line is applied again
// on every start and the schema reports the version before it. 0038 shipped that way: harmless only
// because its UPDATE touches nothing the second time, which the next migration cannot be relied on to be.
func TestEveryMigrationRecordsItself(t *testing.T) {
	name := regexp.MustCompile(`^(archive|krow)/(\d{4})_`)
	for _, f := range MetaMigrations {
		m := name.FindStringSubmatch(f)
		if m == nil {
			t.Errorf("%s: not <component>/<NNNN>_<name>.sql", f)
			continue
		}
		version, _ := strconv.Atoi(m[2])
		body, err := Meta.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("('%s', %d,", m[1], version)
		if !strings.Contains(string(body), "schema_migration") || !strings.Contains(strings.Join(strings.Fields(string(body)), " "), want) {
			t.Errorf("%s does not record itself: add\n  INSERT OR IGNORE INTO schema_migration (component, version, applied_at)\n  VALUES ('%s', %d, unixepoch() * 1000);", f, m[1], version)
		}
	}
}
