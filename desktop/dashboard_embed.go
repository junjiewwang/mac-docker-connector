package main

import (
	"embed"
	"io/fs"
)

// dashboardFiles holds the real HTML/CSS/JS files of the dashboard; they are
// embedded at build time and served from the same binary as the API.
//
//go:embed dashboard
var dashboardFiles embed.FS

func dashboardAssets() fs.FS {
	assets, err := fs.Sub(dashboardFiles, "dashboard")
	if err != nil {
		panic(err) // the directory is embedded; this cannot fail at run time
	}
	return assets
}
