// Package extension installs the pier tools (pier_deploy, pier_tunnel) into a
// harness session. The tools own the tunnels they start; Close stops them.
package extension

import (
	"context"

	piertools "github.com/c1ayooo/4zpier/tools"
	"github.com/chainreactors/cyber/core/extension"
)

// Config is reserved for future product wiring; the pier tools need no
// instance configuration.
type Config struct{}

// Extension installs the tool set.
type Extension struct {
	tools *piertools.Tools
}

func New(Config) *Extension { return &Extension{tools: piertools.New()} }

func (e *Extension) Load(scope *extension.Scope) error {
	tools, err := e.tools.Tools()
	if err != nil {
		return err
	}
	return extension.Add(scope, tools...)
}

func (e *Extension) Close(context.Context) error {
	e.tools.Close()
	return nil
}

var _ extension.Extension = (*Extension)(nil)
