package gitwork

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"issue-desk-worker/internal/process"
)

// ErrMirrorUnidentified means fsck failed but no broken object could be named.
// It is not terminal: the next attempt can run again once concurrent writers settle.
var ErrMirrorUnidentified = errors.New("制御用リポジトリの破損箇所を特定できません。次の機会にやり直します")

// Stages of the mirror check that can fail. They are fixed words, safe to show.
const (
	mirrorStageFirstFsck    = "最初のfsck"
	mirrorStageCopyFsck     = "検査用コピーのfsck"
	mirrorStageUnidentified = "破損箇所の特定"
	mirrorStageNonObject    = "object名でないファイル"
	mirrorStageRestore      = "objectの復元"
	mirrorStageAfterRepair  = "修復後のfsck"
)

// MirrorFailure names the stage of the mirror check that failed and the end of
// the redacted fsck stderr. The cause stays reachable through Unwrap.
type MirrorFailure struct {
	Stage string
	Tail  string
	Err   error
}

func (e *MirrorFailure) Error() string { return e.Err.Error() + e.Detail() }
func (e *MirrorFailure) Unwrap() error { return e.Err }

// Detail is the stage and the bounded, redacted stderr tail; it carries no URL or credential.
func (e *MirrorFailure) Detail() string {
	if e.Tail == "" {
		return fmt.Sprintf("（段: %s）", e.Stage)
	}
	return fmt.Sprintf("（段: %s）: %s", e.Stage, e.Tail)
}

// mirrorRecheckLimit is the number of inspections when no broken object can be named.
const mirrorRecheckLimit = 2

// inspectAndRepairMirror handles a failed first fsck; the caller holds the repository
// lock. When no broken object is named, fsck is taken again under the lock, since a
// writer that has finished leaves a sound mirror. If it stays unidentified the
// non-terminal ErrMirrorUnidentified is returned so a later attempt can retry.
func inspectAndRepairMirror(ctx context.Context, c Config, mirror string, first process.Result) error {
	firstStderr := first.Err
	var err error
	for attempt := 0; attempt < mirrorRecheckLimit; attempt++ {
		_, err = inspectMirror(ctx, c, mirror, firstStderr, func(copy string, objects []string) error {
			return repairMirror(ctx, c, mirror, copy, objects, nil)
		})
		var recovery *MirrorRecoveryRequired
		unidentified := errors.Is(err, ErrMirrorUnidentified)
		recoveryNeeded := errors.As(err, &recovery)
		mirrorCorrupt := errors.Is(err, ErrMirrorCorrupt)
		var staged *MirrorFailure
		unclassified := mirrorCorrupt && !errors.As(err, &staged)
		reflogRace := unclassified && strings.Contains(first.Err, "invalid reflog entry")
		if !unidentified && !recoveryNeeded && !unclassified {
			break
		}
		check, runErr := c.Run(ctx, c.Root, "--git-dir", mirror, "fsck", "--full")
		if runErr != nil {
			return runErr
		}
		if check.Code == 0 {
			return nil
		}
		current := check.Out + "\n" + check.Err
		initial := first.Out + "\n" + first.Err
		persistent := sameMirrorFailure(initial, current)
		if unidentified && persistent {
			previous := map[string]bool{}
			for _, match := range reflogObject.FindAllString(initial, -1) {
				previous[match] = true
			}
			for _, match := range reflogObject.FindAllStringSubmatch(current, -1) {
				if !previous[match[0]] {
					continue
				}
				object, inspectErr := c.Run(ctx, c.Root, "--git-dir", mirror, "cat-file", "-e", match[2])
				if inspectErr != nil {
					return inspectErr
				}
				if object.Code != 0 {
					return mirrorFailure(mirrorStageRestore, check.Err, ErrMirrorCorrupt)
				}
			}
		}
		recoveryAvailable := recoveryNeeded && !persistent
		if recoveryAvailable {
			// A concurrent repack can remove loose paths while leaving their objects
			// available in packs. Recovery still applies if a candidate is unreadable.
			recoveryAvailable = len(recovery.Objects) > 0
			for _, id := range recovery.Objects {
				object, inspectErr := c.Run(ctx, c.Root, "--git-dir", mirror, "cat-file", "-e", id)
				if inspectErr != nil {
					return inspectErr
				}
				if object.Code != 0 {
					recoveryAvailable = false
					break
				}
			}
		}
		if !persistent && (reflogRace || recoveryAvailable) {
			// Ref and reflog updates can race fsck's object scan. Keep a reflog-only
			// failure retryable and leave the mirror intact for the next full check.
			reachable, runErr := c.Run(ctx, c.Root, "--git-dir", mirror, "fsck", "--full", "--no-reflogs")
			if runErr != nil {
				return runErr
			}
			if reachable.Code == 0 {
				return mirrorFailure(mirrorStageUnidentified, check.Err, ErrMirrorUnidentified)
			}
		}
		if !unidentified && (persistent || !reflogRace && !recoveryAvailable) {
			break
		}
		first = check
		if check.Err != "" {
			firstStderr = check.Err
		}
	}
	if err != nil {
		var staged *MirrorFailure
		if errors.Is(err, ErrMirrorCorrupt) && !errors.As(err, &staged) {
			err = mirrorFailure(mirrorStageFirstFsck, firstStderr, err)
		}
		return err
	}
	check, err := c.Run(ctx, c.Root, "--git-dir", mirror, "fsck", "--full")
	if err != nil {
		return err
	}
	if check.Code != 0 {
		return mirrorFailure(mirrorStageAfterRepair, check.Err, ErrMirrorCorrupt)
	}
	return nil
}

var reflogObject = regexp.MustCompile(`(?m)^error: ([^\n]+): invalid reflog entry ([a-f0-9]{40})\b`)

func sameMirrorFailure(first, latest string) bool {
	for _, pattern := range []*regexp.Regexp{reflogObject, missingMirrorObject} {
		previous := map[string]bool{}
		for _, match := range pattern.FindAllString(first, -1) {
			previous[match] = true
		}
		for _, match := range pattern.FindAllString(latest, -1) {
			if previous[match] {
				return true
			}
		}
	}
	return false
}

// mirrorFailure wraps err with the stage and the tail of the redacted fsck stderr.
// Full object names are shortened: the diagnostic names the broken object without
// publishing a complete name of unpublished work.
func mirrorFailure(stage, stderr string, err error) error {
	short := fullObjectName.ReplaceAllStringFunc(stderr, func(id string) string { return id[:12] + "…" })
	// Whole URLs go before the tail is cut: host and path name the remote.
	short = urlInDiagnostic.ReplaceAllString(short, "[URL]")
	short = diagnosticAuthHeader.ReplaceAllString(short, "$1[REDACTED]")
	short = diagnosticCredential.ReplaceAllString(short, "$1=[REDACTED]")
	return &MirrorFailure{Stage: stage, Tail: gitStderrTail(short), Err: err}
}

var fullObjectName = regexp.MustCompile(`[0-9a-f]{40}`)
var urlInDiagnostic = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://\S*`)

var diagnosticAuthHeader = regexp.MustCompile(`(?i)((?:proxy-)?authorization:[ \t]*)[^\r\n]+`)
var diagnosticCredential = regexp.MustCompile(`(?i)\b(password|passwd|token|api[-_]?key|secret)[ \t]*=[ \t]*(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;]+)`)
