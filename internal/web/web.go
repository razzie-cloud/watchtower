// Package web embeds Watchtower's templates and browser assets.
package web

import (
	"embed"
	"html/template"
	"io"
	"io/fs"
)

//go:embed templates.html static
var assets embed.FS
var templates = template.Must(template.New("watchtower").ParseFS(assets, "templates.html"))

func Render(out io.Writer, v any, fragment bool) error {
	name := "page"
	if fragment {
		name = "app"
	}
	return templates.ExecuteTemplate(out, name, v)
}
func Static() fs.FS { f, _ := fs.Sub(assets, "static"); return f }
