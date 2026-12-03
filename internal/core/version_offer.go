package core

import "context"

type versionOfferKey struct{}

type versionOffer struct {
	selector string
	release  Release
}

// WithVersionOffer carries the concrete release shown for a logical slot.
// The resolver still checks current policy and availability before opening it.
func WithVersionOffer(ctx context.Context, selector string, release Release) context.Context {
	if !IsExplicitVersionSlotSelector(selector) || release.ID == "" || IsExplicitVersionSlotSelector(release.ID) || IsAutoVersionSelector(release.ID) {
		return ctx
	}
	return context.WithValue(ctx, versionOfferKey{}, versionOffer{selector: selector, release: release})
}

func PlaybackVersionOffer(ctx context.Context, selector string) Release {
	offer, _ := ctx.Value(versionOfferKey{}).(versionOffer)
	if offer.selector == selector {
		return offer.release
	}
	return Release{}
}
