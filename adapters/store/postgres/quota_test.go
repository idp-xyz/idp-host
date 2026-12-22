package postgres

import "testing"

func TestAnOwnersLimitIsItsShareRoundedUpAndAtLeastOne(t *testing.T) {
	for _, c := range []struct{ tenant, share, want int }{
		{10, 0, 0}, {0, 60, 0}, {10, 60, 6}, {10, 55, 6}, {10, 1, 1}, {1, 1, 1}, {3, 50, 2}, {5, 100, 5}, {100000, 100, 100000}, {7, 33, 3},
	} {
		if got := ownerLimit(c.tenant, c.share); got != c.want {
			t.Errorf("%d%% of %d: %d, want %d", c.share, c.tenant, got, c.want)
		}
	}
}
