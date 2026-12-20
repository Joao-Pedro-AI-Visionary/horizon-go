package opsalerts

import "testing"

func TestJobDisplayName(t *testing.T) {
	for job, want := range map[string]string{"collect": "Coleta", "cleanup": "Limpeza", "scoring": "Pontuação", "other": "other"} {
		if got := JobDisplayName(job); got != want {
			t.Errorf("JobDisplayName(%q) = %q, want %q", job, got, want)
		}
	}
}
