package requestmetadata

import (
	"maps"

	"github.com/apus-run/gala/pkg/ctxkey"
)

// RequestMetadata is the legacy single-value request metadata map.
type RequestMetadata map[string]string

// Clone returns an independent copy and preserves nil.
func (m RequestMetadata) Clone() RequestMetadata { return maps.Clone(m) }

// LegacyKey is shared by Gala and the transports.
var LegacyKey = ctxkey.NewContextKey[RequestMetadata]()
