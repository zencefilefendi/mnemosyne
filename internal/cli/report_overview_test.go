package cli

import "testing"

func TestOverviewMoneyDoesNotDisplaySmallChargesAsFree(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{"0", "0.00"},
		{"2.4452276", "2.45"},
		{"0.00032", "0.000320"},
		{"0.000000125", "<0.000001"},
		{"0.01", "0.01"},
	} {
		if got := overviewMoney(exactMoney(tc.value)); got != tc.want {
			t.Fatalf("money %s displayed as %s, want %s", tc.value, got, tc.want)
		}
	}
}
