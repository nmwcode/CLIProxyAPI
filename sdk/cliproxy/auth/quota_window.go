package auth

import (
	"strconv"
	"strings"
	"time"
)

// QuotaWindow is one credential-level usage window decoded from passive signals.
type QuotaWindow struct {
	Name        string
	Length      time.Duration
	UsedPercent float64
	ResetAt     time.Time
}

// QuotaWindows decodes the credential-level windows of the last observation,
// shortest first. Windows without both usage and a reset instant are omitted.
func QuotaWindows(provider string, quota QuotaState) []QuotaWindow {
	if len(quota.Signals) == 0 {
		return nil
	}
	var windows []QuotaWindow
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "claude":
		for _, window := range []QuotaWindow{
			{Name: "5h", Length: 5 * time.Hour},
			{Name: "7d", Length: 7 * 24 * time.Hour},
		} {
			used, okUsed := quotaSignalFloat(quota, claudeUnifiedWindowHeader(window.Name, "Utilization"))
			reset, okReset := quotaSignalFloat(quota, claudeUnifiedWindowHeader(window.Name, "Reset"))
			if !okUsed || !okReset || reset <= 0 {
				continue
			}
			window.UsedPercent = used * 100
			window.ResetAt = time.Unix(int64(reset), 0)
			windows = append(windows, window)
		}
	case "codex":
		for _, name := range []string{"Primary", "Secondary"} {
			prefix := "X-Codex-" + name + "-"
			used, okUsed := quotaSignalFloat(quota, prefix+"Used-Percent")
			minutes, okMinutes := quotaSignalFloat(quota, prefix+"Window-Minutes")
			if !okUsed || !okMinutes || minutes <= 0 {
				continue
			}
			var resetAt time.Time
			if reset, ok := quotaSignalFloat(quota, prefix+"Reset-At"); ok && reset > 0 {
				resetAt = time.Unix(int64(reset), 0)
			} else if after, okAfter := quotaSignalFloat(quota, prefix+"Reset-After-Seconds"); okAfter && !quota.ObservedAt.IsZero() {
				resetAt = quota.ObservedAt.Add(time.Duration(after) * time.Second)
			} else {
				continue
			}
			length := time.Duration(minutes) * time.Minute
			windows = append(windows, QuotaWindow{
				Name:        quotaWindowName(length),
				Length:      length,
				UsedPercent: used,
				ResetAt:     resetAt,
			})
		}
		if len(windows) == 2 && windows[0].Length > windows[1].Length {
			windows[0], windows[1] = windows[1], windows[0]
		}
	}
	return windows
}

func quotaWindowName(length time.Duration) string {
	if length%(24*time.Hour) == 0 {
		return strconv.Itoa(int(length/(24*time.Hour))) + "d"
	}
	return strconv.Itoa(int(length/time.Hour)) + "h"
}

func quotaSignalFloat(quota QuotaState, name string) (float64, bool) {
	value, err := strconv.ParseFloat(strings.TrimSpace(quota.Signals[name]), 64)
	return value, err == nil
}
