package service

// SetBootRuns holds the boot's replacement of the runs value for a test.
func SetBootRuns(fn func()) { bootRuns = func(func() func(string) string, string, func()) { fn() } }

// ResetBootRuns restores the boot's replacement of the runs value.
func ResetBootRuns() { bootRuns = mateBootRuns }
