package grpc

import (
	"testing"

	"github.com/miru-project/miru-core/proto/generate/proto"
	"github.com/stretchr/testify/assert"
)

func TestTrackerProvidersMatchTheSchema(t *testing.T) {
	for n, name := range proto.TrackerProvider_name {
		p := proto.TrackerProvider(n)
		back, err := fromProtoProvider(p)
		if p == proto.TrackerProvider_TRACKER_PROVIDER_UNSPECIFIED {
			assert.Error(t, err)
			continue
		}
		assert.NoError(t, err, name)
		assert.Equal(t, p, toProtoProvider(back), name)
	}
}
