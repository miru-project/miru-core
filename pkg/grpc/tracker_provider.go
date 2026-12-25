package grpc

import (
	"strings"

	"github.com/miru-project/miru-core/ent/tracker"
	"github.com/miru-project/miru-core/proto/generate/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const providerPrefix = "TRACKER_PROVIDER_"

// Both enums name a provider alike: TRACKER_PROVIDER_TMDB is "tmdb".
func toProtoProvider(p tracker.Provider) proto.TrackerProvider {
	return proto.TrackerProvider(proto.TrackerProvider_value[providerPrefix+strings.ToUpper(string(p))])
}

func fromProtoProvider(p proto.TrackerProvider) (tracker.Provider, error) {
	provider := tracker.Provider(strings.ToLower(strings.TrimPrefix(p.String(), providerPrefix)))
	if err := tracker.ProviderValidator(provider); err != nil {
		return "", status.Errorf(codes.InvalidArgument, "unknown tracker provider %v", p)
	}
	return provider, nil
}
