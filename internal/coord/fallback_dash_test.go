package coord

import (
	"bytes"
	"testing"
)

// The dashboard names a machine's role where it names an overflow worker.
func TestTheDashboardNamesAFallbackMachine(t *testing.T) {
	if want := "m.fallback ? 'Fallback worker' : ''"; !bytes.Contains(dashboardHTML, []byte(want)) {
		t.Errorf("the dashboard has no %q", want)
	}
}
