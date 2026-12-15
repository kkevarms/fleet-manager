package main

import "embed"

//go:embed web/index.html
var webUI embed.FS
