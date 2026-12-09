package cmd

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"unicode/utf16"

	"github.com/civitai/cli/internal/appapi"
)

const (
	changelogFlag     = "--changelog"
	changelogFileFlag = "--changelog-file"
)

// resolveSubmitChangelog turns `--changelog <text>` / `--changelog-file <path>`
// (mutually exclusive; cobra enforces that) into the notes `app submit` sends
// as `changelog`, or "" when there are none.
//
// Surrounding whitespace is trimmed, so a file's trailing newline is not part
// of the notes, and notes that are only whitespace are no notes: the key is
// then absent from the body, exactly as when neither flag is given.
//
// Refusals, all before anything is packaged or sent:
//   - over appapi.MaxChangelogLength: ErrUsage (exit 2), a bad flag value;
//   - a --changelog-file path that does not exist or is a directory: ErrUsage
//     (exit 2), the same split README's exit-code-2 section publishes for
//     every other file a flag names;
//   - a file that exists and cannot be read: untagged (exit 1), a filesystem
//     failure rather than a mistake about the invocation.
func resolveSubmitChangelog(text, file string) (string, error) {
	src := changelogFlag
	if file != "" {
		src = changelogFileFlag
		info, err := os.Stat(file)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return "", asUsageError(fmt.Errorf("%s %s: no such file", changelogFileFlag, file))
		case err != nil:
			return "", fmt.Errorf("%s: %w", changelogFileFlag, err)
		case info.IsDir():
			return "", asUsageError(fmt.Errorf("%s %s is a directory — pass a text file holding the notes", changelogFileFlag, file))
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("%s: %w", changelogFileFlag, err)
		}
		text = string(raw)
	}
	text = strings.TrimSpace(text)
	if n := changelogLength(text); n > appapi.MaxChangelogLength {
		return "", asUsageError(fmt.Errorf("%s is %d characters; the limit is %d — shorten the notes and submit again",
			src, n, appapi.MaxChangelogLength))
	}
	return text, nil
}

// changelogLength counts s the way the server does: UTF-16 code units (a
// JavaScript string's length). Counting runes instead would accept notes full
// of emoji that the server then refuses with a 400, failing the whole submit.
func changelogLength(s string) int {
	return len(utf16.Encode([]rune(s)))
}
