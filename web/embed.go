// Package web встраивает в бинарник временную демо-страницу.
package web

import (
	"embed"
	"io/fs"
)

//go:embed demo
var files embed.FS

// Demo возвращает файлы демо-страницы (index.html, app.js).
func Demo() fs.FS {
	sub, err := fs.Sub(files, "demo")
	if err != nil {
		panic(err)
	}
	return sub
}
