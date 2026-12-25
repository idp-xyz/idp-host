package postgres

import (
	"slices"
	"strings"
	"testing"

	"idp-host/migrations"
)

// D428: an embedded migration that the database lacks although a later one ran is named; one that is later than all it has is only pending.
func TestMissingMigrationsAreTheOnesALaterOneRanWithout(t *testing.T) {
	known := []migration{{version: 1, name: "0001_a.sql"}, {version: 2, name: "0002_b.sql"}, {version: 3, name: "0003_c.sql"}, {version: 4, name: "0004_d.sql"}}
	for name, c := range map[string]struct {
		applied []int
		want    []string
	}{
		"a new database":                       {nil, nil},
		"up to date":                           {[]int{1, 2, 3, 4}, nil},
		"some to run":                          {[]int{1, 2}, nil},
		"one is missing":                       {[]int{1, 3, 4}, []string{"0002_b.sql"}},
		"in any order, and one more to run":    {[]int{3, 1}, []string{"0002_b.sql"}},
		"several, the first one too":           {[]int{4}, []string{"0001_a.sql", "0002_b.sql", "0003_c.sql"}},
		"the database is of a later program":   {[]int{1, 2, 3, 4, 5, 6}, nil},
		"later, and one of ours is missing":    {[]int{1, 2, 4, 9}, []string{"0003_c.sql"}},
		"a later program's, with none of ours": {[]int{9}, []string{"0001_a.sql", "0002_b.sql", "0003_c.sql", "0004_d.sql"}},
	} {
		if got := missingMigrations(c.applied, known); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// The embedded files are numbered from 1 without a gap or a number used twice, and every one is taken: a file left out of a release is found here and not in a database.
func TestTheEmbeddedMigrationsAreNumberedWithoutAGap(t *testing.T) {
	known := load()
	for i, m := range known {
		if m.version != i+1 {
			t.Fatalf("migration %d of the embedded ones is %s", i+1, m.name)
		}
	}
	files, err := migrations.FS.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	if len(known) == 0 || len(known) != len(files) {
		var names []string
		for _, f := range files {
			names = append(names, f.Name())
		}
		t.Errorf("%d migrations are taken of %s", len(known), strings.Join(names, " "))
	}
}
