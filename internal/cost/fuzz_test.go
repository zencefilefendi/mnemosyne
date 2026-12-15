package cost

import "testing"

// Catalogs are user-supplied files; parsing must reject, never panic.
func FuzzParseCatalog(f *testing.F) {
	f.Add([]byte(embeddedCatalog))
	f.Add([]byte(`{"version":"x","rates":[]}`))
	f.Add([]byte(`{"version":"x","version":"y"}`))
	f.Add([]byte(`{"rates":[{"input_per_million":"1e999999"}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = ParseCatalog(data)
	})
}

func FuzzDecimal(f *testing.F) {
	for _, s := range []string{"0", "0.40", "1e3", "-1", "", ".5", "999999999999999999999.000000001"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if v, ok := decimal(s); ok {
			if _, ok := decimal(decimalString(v)); !ok {
				t.Fatalf("round trip rejected: %q -> %q", s, decimalString(v))
			}
		}
	})
}
