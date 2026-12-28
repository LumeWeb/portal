package indexd

import (
	"encoding/json"

	sdk "go.sia.tech/siastorage"
)

// ObjectMetadata is embedded in each SDK object before pinning. It attributes
// the object to its portal protocol and key, enabling the indexer to be used
// as a source of truth for object provenance.
type ObjectMetadata struct {
	Protocol  string `json:"protocol"`
	ObjectKey string `json:"objectKey"`
}

// SetObjectMetadata returns a copy of obj carrying protocol/key metadata.
// The fork has no in-place update: pinning this copy persists it with the object's slabs.
func SetObjectMetadata(obj *sdk.Object, protocol, objectKey string) (*sdk.Object, error) {
	meta := ObjectMetadata{
		Protocol:  protocol,
		ObjectKey: objectKey,
	}
	data, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	return obj.WithMetadata(data), nil
}
