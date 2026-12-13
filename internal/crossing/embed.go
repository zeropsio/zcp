package crossing

import (
	"embed"
	"path"
)

// Repository is the loader's release repository its manifests name.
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
	return Assets{
		Boot: read(BootAsset), BootManifest: read(BootAsset + ".manifest.json"),
		Loader: read(LoaderAsset), LoaderManifest: read(LoaderAsset + ".manifest.json"),
		Root: read("root.json"), Repository: Repository,
	}
}

// Present says whether this binary was built with files to cross with; Verify still judges them.
func (a Assets) Present() bool {
	return len(a.Boot) > 0 || len(a.Loader) > 0 || len(a.BootManifest) > 0 || len(a.LoaderManifest) > 0 || len(a.Root) > 0
}
