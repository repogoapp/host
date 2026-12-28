package rpc

import (
	"cmp"

	"github.com/repogoapp/host/internal/errkind"
)

// ProjectPath is the project's folder a plugin request names: `path`, or
// `project` from an app that still sends that name. A newer app sends both, so
// it also works with a host that knows only the older one.
func ProjectPath(path, project string) (string, error) {
	if path != "" && project != "" && path != project {
		return "", errkind.ErrInvalid.Errorf("path and project name different folders; send path")
	}
	return cmp.Or(path, project), nil
}
