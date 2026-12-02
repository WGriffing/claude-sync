package sync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
)

// isTranscript reports whether relPath is a Claude Code session transcript
// (including subagent transcripts). Transcripts are append-only JSONL files
// that a running session keeps writing to, so pull must never shrink one or
// replace it underneath that session.
func isTranscript(relPath string) bool {
	return strings.HasPrefix(relPath, "projects/") && strings.HasSuffix(relPath, ".jsonl")
}

var errTranscriptDiverged = errors.New("transcript copies diverged and cannot be merged safely")

const transcriptWriteAttempts = 3

// applyTranscript brings the local transcript at fullPath up to date with the
// remote copy without ever losing a local line:
//   - remote extends local: only the new tail is written, at the end of the
//     same file, so an open session keeps appending to the file it has open;
//   - remote is an older prefix of local (or equal): local is left alone;
//   - otherwise the copies are merged by entry uuid, keeping every local line
//     byte for byte and inserting remote-only lines by timestamp.
//
// The local file is re-checked just before writing, and the work is redone if
// a session appended to it in the meantime.
func applyTranscript(fullPath string, remote []byte) error {
	for attempt := 0; attempt < transcriptWriteAttempts; attempt++ {
		local, err := os.ReadFile(fullPath)
		if errors.Is(err, os.ErrNotExist) {
			return os.WriteFile(fullPath, remote, 0600)
		}
		if err != nil {
			return err
		}

		var content []byte
		var offset int64
		switch {
		case bytes.HasPrefix(local, remote):
			return nil
		case bytes.HasPrefix(remote, local):
			content, offset = remote[len(local):], int64(len(local))
		default:
			merged, err := mergeTranscripts(local, remote)
			if err != nil {
				return err
			}
			content, offset = merged, 0
		}

		written, err := writeIfUnchanged(fullPath, int64(len(local)), content, offset)
		if err != nil {
			return err
		}
		if written {
			return nil
		}
	}
	return fmt.Errorf("transcript kept changing while being updated")
}

// writeIfUnchanged writes content at offset in place (same inode, no
// truncation) if the file is still expectedSize bytes long. It reports false
// when the file changed size, so the caller can recompute.
func writeIfUnchanged(fullPath string, expectedSize int64, content []byte, offset int64) (bool, error) {
	f, err := os.OpenFile(fullPath, os.O_RDWR, 0600)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if info.Size() != expectedSize {
		return false, nil
	}
	if _, err := f.WriteAt(content, offset); err != nil {
		return false, err
	}
	return true, nil
}

type transcriptLine struct {
	text      string
	key       string
	timestamp string
}

// parseTranscript splits JSONL into lines keyed for deduplication: entries
// with a uuid by uuid and type, anything else by its exact text. Lines without
// a timestamp inherit the previous line's, so they stay next to it.
// Unparseable lines (a write cut off mid-line) are returned separately.
func parseTranscript(data []byte) (lines []transcriptLine, torn []string) {
	ts := ""
	for _, raw := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var entry struct {
			UUID      string `json:"uuid"`
			Type      string `json:"type"`
			Timestamp string `json:"timestamp"`
		}
		if err := json.Unmarshal([]byte(raw), &entry); err != nil {
			torn = append(torn, raw)
			continue
		}
		if entry.Timestamp != "" {
			ts = entry.Timestamp
		}
		key := "line:" + raw
		if entry.UUID != "" {
			key = "uuid:" + entry.UUID + ":" + entry.Type
		}
		lines = append(lines, transcriptLine{text: raw, key: key, timestamp: ts})
	}
	return lines, torn
}

// mergeTranscripts returns local with every remote-only line inserted by
// timestamp. Local lines are kept in order and unchanged, so the result is
// never shorter than local. A remote line cut off mid-write is dropped when
// local holds its complete form; otherwise the merge is refused.
func mergeTranscripts(local, remote []byte) ([]byte, error) {
	localLines, _ := parseTranscript(local)
	remoteLines, remoteTorn := parseTranscript(remote)

	for _, t := range remoteTorn {
		if !bytes.Contains(local, []byte(t)) {
			return nil, errTranscriptDiverged
		}
	}

	seen := make(map[string]bool, len(localLines))
	for _, l := range localLines {
		seen[l.key] = true
	}
	var extra []transcriptLine
	for _, r := range remoteLines {
		if seen[r.key] {
			continue
		}
		seen[r.key] = true
		extra = append(extra, r)
	}
	sort.SliceStable(extra, func(i, j int) bool { return extra[i].timestamp < extra[j].timestamp })

	var out bytes.Buffer
	out.Grow(len(local) + len(remote))
	localRaw := strings.Split(string(local), "\n")
	if localRaw[len(localRaw)-1] == "" {
		localRaw = localRaw[:len(localRaw)-1]
	}

	// Walk the raw local lines (blank and unparseable ones included, so no
	// local byte is dropped) alongside their parsed timestamps.
	parsed := 0
	ts := ""
	j := 0
	for _, raw := range localRaw {
		if parsed < len(localLines) && localLines[parsed].text == raw {
			ts = localLines[parsed].timestamp
			parsed++
			for j < len(extra) && extra[j].timestamp < ts {
				out.WriteString(extra[j].text)
				out.WriteByte('\n')
				j++
			}
		}
		out.WriteString(raw)
		out.WriteByte('\n')
	}
	for ; j < len(extra); j++ {
		out.WriteString(extra[j].text)
		out.WriteByte('\n')
	}

	if !bytes.HasSuffix(local, []byte("\n")) && len(local) > 0 && len(extra) == 0 {
		// Nothing to add: hand local back untouched rather than adding a newline.
		return local, nil
	}
	return out.Bytes(), nil
}
