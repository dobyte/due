package file

import (
	"github.com/dobyte/due/v2/config"
	"github.com/dobyte/due/v2/etc"
)

const (
	defaultPath = "./config"
	defaultMode = config.ReadOnly
)

const (
	defaultPathKey  = "etc.config.file.path"
	defaultModeKey  = "etc.config.file.mode"
	defaultFilesKey = "etc.config.file.files"
)

// Option configures a [Source].
type Option func(o *options)

type options struct {
	// Path of the config file or config directory.
	path string

	// Read-write mode.
	// It supports read-only, write-only and read-write; the default is read-only.
	mode config.Mode

	// Selected files relative to the source path. An empty list selects nothing.
	files []string
}

func defaultOptions() *options {
	return &options{
		path:  etc.Get(defaultPathKey, defaultPath).String(),
		mode:  config.Mode(etc.Get(defaultModeKey, defaultMode).String()),
		files: etc.Get(defaultFilesKey, []string{}).Strings(),
	}
}

// WithPath sets the path of the config file or config directory.
func WithPath(path string) Option {
	return func(o *options) { o.path = path }
}

// WithMode sets the read-write mode.
func WithMode(mode config.Mode) Option {
	return func(o *options) { o.mode = mode }
}

// WithFiles selects files relative to the source path for loading, storing and watching.
// The default list is empty. WithFiles() clears any configured list, selecting
// no files. Use WithFiles("*") to select all files.
//
// Entries match literally except for "*", which matches any sequence of characters,
// including path separators. Empty and duplicate entries are ignored.
// Explicit loads and stores of files outside the selection are rejected.
func WithFiles(files ...string) Option {
	return func(o *options) { o.files = files }
}
