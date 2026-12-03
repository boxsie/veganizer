package persona

// samples are the lines the settings tab shows under a row, verbatim from the
// mock (internal/home/testdata/6-settings.json). It has none for the other
// presets.
var samples = map[string]string{
	Explainer: "short version: yes. long version: the unique index lands in `20261102_invoice_runs.sql`, so…",
	Terse:     "🔴 `pdf/job.go:41` retry reuses the idempotency key. fix before merge.",
}

// Sample is an example of how the preset with the given key writes, or "" when
// there is none.
func Sample(key string) string { return samples[key] }
