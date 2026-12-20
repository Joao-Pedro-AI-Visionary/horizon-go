package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jpdev/horizon-go/internal/adapters/mail/resend"
	"github.com/jpdev/horizon-go/internal/adapters/store/postgres"
	"github.com/jpdev/horizon-go/internal/enrich"
	"github.com/jpdev/horizon-go/internal/opsalerts"
)

// scorerWithAlerts reports a scoring pause and its recovery as the
// "Pontuação" job in the admin alerts badge and, when RESEND_API_KEY and
// RESET_EMAIL_TO are set (same variables as cmd/api), by e-mail. A paused
// scorer means the public feed stops updating, so it must not stay silent.
func scorerWithAlerts(s *enrich.Scorer, pool *pgxpool.Pool, log *slog.Logger) *enrich.Scorer {
	alerts := &opsalerts.Service{
		Store:    postgres.ReadRepo{DB: pool},
		Cooldown: opsalerts.DefaultCooldown,
		Timezone: opsalerts.DefaultTimezone,
		Log:      log,
	}
	key, to := strings.TrimSpace(os.Getenv("RESEND_API_KEY")), strings.TrimSpace(os.Getenv("RESET_EMAIL_TO"))
	if key != "" && to != "" {
		from := strings.TrimSpace(os.Getenv("RESET_FROM"))
		if from == "" {
			from = "Horizon <onboarding@resend.dev>"
		}
		alerts.Mailer, alerts.To = &resend.Client{APIKey: key, From: from}, to
	}
	brt, err := time.LoadLocation(opsalerts.DefaultTimezone)
	if err != nil {
		brt = time.UTC
	}
	// Notify does network I/O: never block the scoring worker on it.
	s.OnPause = func(ctx context.Context, ev enrich.PauseEvent) {
		at := time.Now()
		cause := fmt.Errorf("%d itens sem nota, o feed parou de atualizar; nova tentativa às %s (BRT): %w",
			ev.Pending, ev.ResumeAt.In(brt).Format("15:04"), ev.Err)
		go alerts.JobFailed(context.WithoutCancel(ctx), "scoring", at, at, cause)
	}
	s.OnResume = func(ctx context.Context, _ time.Duration) {
		at := time.Now()
		go alerts.JobRecovered(context.WithoutCancel(ctx), "scoring", at, at)
	}
	return s
}
