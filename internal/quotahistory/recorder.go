// Package quotahistory keeps a bounded on-disk history of passively observed
// credential quota windows, so the management UI can chart past usage and burn
// rate without a browser staying open. It never calls providers.
package quotahistory

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	fileName       = "quota-history.jsonl"
	sampleInterval = time.Minute
	retention      = 30 * 24 * time.Hour
	// Unchanged usage is still recorded this often, so a flat line is
	// distinguishable from missing data.
	unchangedInterval = 30 * time.Minute
)

// Window is one quota window of a sample; times are Unix seconds.
type Window struct {
	Name          string  `json:"name"`
	LengthSeconds int64   `json:"length_seconds"`
	UsedPercent   float64 `json:"used_percent"`
	ResetAt       int64   `json:"reset_at"`
}

// Sample is the quota of one credential at one instant.
type Sample struct {
	At        int64    `json:"at"`
	AuthIndex string   `json:"auth_index"`
	Provider  string   `json:"provider"`
	Windows   []Window `json:"windows"`
}

// Recorder samples credentials and retains their quota history.
type Recorder struct {
	mu        sync.RWMutex
	path      string
	samples   []Sample
	last      map[string]Sample
	nextPrune time.Time
}

// Default is the recorder shared by the service and the management API.
var Default = &Recorder{}

// Run loads the history stored in dir and samples list until ctx is done.
func (r *Recorder) Run(ctx context.Context, dir string, list func() []*coreauth.Auth) {
	if errOpen := r.open(dir, time.Now()); errOpen != nil {
		log.WithError(errOpen).Warn("quota history: failed to load, recording is disabled")
		return
	}
	ticker := time.NewTicker(sampleInterval)
	defer ticker.Stop()
	for {
		if errRecord := r.record(list(), time.Now()); errRecord != nil {
			log.WithError(errRecord).Warn("quota history: failed to save samples")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Since returns the samples taken at or after since, oldest first.
func (r *Recorder) Since(since time.Time) []Sample {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Sample, 0, len(r.samples))
	for _, sample := range r.samples {
		if sample.At >= since.Unix() {
			out = append(out, sample)
		}
	}
	return out
}

func (r *Recorder) open(dir string, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.path = filepath.Join(dir, fileName)
	r.samples = nil
	r.last = make(map[string]Sample)
	data, errRead := os.ReadFile(r.path)
	if errRead != nil && !errors.Is(errRead, os.ErrNotExist) {
		return fmt.Errorf("read quota history: %w", errRead)
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		var sample Sample
		// A crash can truncate the final line; the rest stays usable.
		if errDecode := json.Unmarshal(scanner.Bytes(), &sample); errDecode != nil {
			continue
		}
		r.samples = append(r.samples, sample)
		r.last[sample.AuthIndex] = sample
	}
	if errScan := scanner.Err(); errScan != nil {
		return fmt.Errorf("scan quota history: %w", errScan)
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		// Appending to a truncated line would corrupt the next sample too.
		if errRewrite := r.rewriteLocked(r.samples); errRewrite != nil {
			return errRewrite
		}
	}
	return r.pruneLocked(now)
}

func (r *Recorder) record(auths []*coreauth.Auth, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var added []Sample
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		observedAt := auth.Quota.ObservedAt.Unix()
		windows := coreauth.QuotaWindows(auth.Provider, auth.Quota)
		if fable, ok := coreauth.FableQuotaWindow(auth.Provider, auth.Quota); ok {
			windows = append(windows, fable)
		}
		if len(windows) == 0 || auth.Quota.ObservedAt.IsZero() {
			continue
		}
		sample := Sample{At: observedAt, AuthIndex: auth.EnsureIndex(), Provider: auth.Provider}
		for _, window := range windows {
			sample.Windows = append(sample.Windows, Window{
				Name:          window.Name,
				LengthSeconds: int64(window.Length / time.Second),
				UsedPercent:   window.UsedPercent,
				ResetAt:       window.ResetAt.Unix(),
			})
		}
		last, seen := r.last[sample.AuthIndex]
		if seen && (sample.At <= last.At ||
			(slices.Equal(sample.Windows, last.Windows) && sample.At-last.At < int64(unchangedInterval/time.Second))) {
			continue
		}
		r.last[sample.AuthIndex] = sample
		added = append(added, sample)
	}
	if len(added) > 0 {
		r.samples = append(r.samples, added...)
		slices.SortStableFunc(r.samples, func(a, b Sample) int { return int(a.At - b.At) })
		if errAppend := r.appendLocked(added); errAppend != nil {
			return errAppend
		}
	}
	if now.Before(r.nextPrune) {
		return nil
	}
	return r.pruneLocked(now)
}

func encode(samples []Sample) ([]byte, error) {
	var buffer bytes.Buffer
	for _, sample := range samples {
		line, errEncode := json.Marshal(sample)
		if errEncode != nil {
			return nil, fmt.Errorf("encode quota sample: %w", errEncode)
		}
		buffer.Write(line)
		buffer.WriteByte('\n')
	}
	return buffer.Bytes(), nil
}

func (r *Recorder) appendLocked(samples []Sample) (err error) {
	data, errEncode := encode(samples)
	if errEncode != nil {
		return errEncode
	}
	file, errOpen := os.OpenFile(r.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if errOpen != nil {
		return fmt.Errorf("open quota history: %w", errOpen)
	}
	defer func() {
		if errClose := file.Close(); errClose != nil && err == nil {
			err = fmt.Errorf("close quota history: %w", errClose)
		}
	}()
	if _, errWrite := file.Write(data); errWrite != nil {
		return fmt.Errorf("append quota history: %w", errWrite)
	}
	return nil
}

// pruneLocked drops expired samples and rewrites the file when any expired.
func (r *Recorder) pruneLocked(now time.Time) error {
	r.nextPrune = now.Add(24 * time.Hour)
	cutoff := now.Add(-retention).Unix()
	kept := slices.DeleteFunc(slices.Clone(r.samples), func(sample Sample) bool { return sample.At < cutoff })
	if len(kept) == len(r.samples) {
		return nil
	}
	return r.rewriteLocked(kept)
}

// rewriteLocked atomically replaces the stored history with samples.
func (r *Recorder) rewriteLocked(samples []Sample) error {
	data, errEncode := encode(samples)
	if errEncode != nil {
		return errEncode
	}
	temporary := r.path + ".tmp"
	if errWrite := os.WriteFile(temporary, data, 0o600); errWrite != nil {
		return fmt.Errorf("write quota history: %w", errWrite)
	}
	if errRename := os.Rename(temporary, r.path); errRename != nil {
		return fmt.Errorf("replace quota history: %w", errRename)
	}
	r.samples = samples
	return nil
}
