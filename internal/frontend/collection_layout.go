package frontend

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

type CollectionLayout struct {
	Collection Collection
	Rows       []core.HomeRow
}

type CollectionLayoutReader interface {
	OpenCollectionLayout(context.Context, *Viewer, Device, RatingKey) (CollectionLayout, error)
}
