package crossing

import (
	"embed"
	"path"

	"github.com/zeropsio/zcp/internal/release"
)

// Repository is the loader's release repository its release.json names.
const Repository = "zeropsio/mate-loader"

// carried holds the files the release build fetched into assets/ (tools/fetch-loader-assets.sh);
// a build without them carries only .gitkeep and stays on today's updater.
//
//go:embed all:assets
var carried embed.FS

// Carried are the files this binary carries across; empty fields when it was built without them.
func Carried() Assets {
	read := func(name string) []byte {
		b, err := carried.ReadFile(path.Join("assets", name))
		if err != nil {
			return nil
		}
		return b
	}
	return Assets{Boot: read(BootAsset), Loader: read(LoaderAsset), Release: read(release.File), Repository: Repository}
}

// Present says whether this binary was built with files to cross with; Verify still judges them.
func (a Assets) Present() bool {
	return len(a.Boot) > 0 || len(a.Loader) > 0 || len(a.Release) > 0
}
