// Package skill holds the agent guides that ship inside the binary.
package skill

import _ "embed"

// AppleMail is the agent guide for the apple-mail CLI, printed by
// `apple-mail skill`.
//
//go:embed apple-mail/SKILL.md
var AppleMail string
