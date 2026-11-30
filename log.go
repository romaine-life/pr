package pr

import (
	"os"

	"github.com/romaine-life/logline"
)

// Log is where this package's few log lines go: stderr for a pull-request subcommand, strip-owner's
// log once strip-owner's Run points it there (AHT-204).
var Log = logline.New(os.Stderr)
