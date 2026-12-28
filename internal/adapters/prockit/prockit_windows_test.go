package prockit

import "testing"

func TestTaskkillPath(t *testing.T) {
	for root, want := range map[string]string{
		`D:\Win`:  `D:\Win\System32\taskkill.exe`,
		"":        `C:\Windows\System32\taskkill.exe`,
		"Windows": `C:\Windows\System32\taskkill.exe`,
	} {
		t.Setenv("SystemRoot", root)
		if got := taskkillPath(); got != want {
			t.Errorf("SystemRoot %q: got %s, want %s", root, got, want)
		}
	}
}
