// Package dynaext shows PiG the files attached to a session's inputs.
package dynaext

import (
	"context"

	"github.com/MichaelKinsy/PiG/coding/extension"
)

// Images adds the attached images to each request. read reads one attachment from compute. Only the in-box harness leaves it nil.
func Images(read func(context.Context, string) ([]byte, error)) extension.InlineExtension {
	return extension.NamedInlineExtension{Name: "images", Factory: func(api extension.API) error {
		api.OnContext(imageContext(read))
		return nil
	}}
}
