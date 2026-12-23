package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"path"
	"strings"

	webassets "github.com/OMG-Software/Atomiser/web"
)

// Data is the page-specific template data. Render adds these keys, which a
// handler may override but need not supply:
//
//	User      *User      signed-in user or nil
//	SiteTitle string
//	CSRF      string     token for hidden csrf inputs
//	Query     url.Values request query parameters
//	Error     string     shown as an alert by base.html when non-empty
//
// Using any other key that the handler did not supply is an error, so a typo
// fails the page's test rather than rendering blank.
type Data map[string]any

type renderer struct{ pages map[string]*template.Template }

// newRenderer parses every page together with base.html.
func newRenderer() (*renderer, error) {
	funcs := templateFuncs()
	base, err := template.New("base.html").Funcs(funcs).Option("missingkey=error").
		ParseFS(webassets.FS, "templates/base.html")
	if err != nil {
		return nil, err
	}
	r := &renderer{pages: map[string]*template.Template{}}
	err = fs.WalkDir(webassets.FS, "templates", func(name string, d fs.DirEntry, err error) error {
		page := strings.TrimPrefix(name, "templates/")
		if err != nil || d.IsDir() || page == "base.html" || path.Ext(name) != ".html" {
			return err
		}
		src, err := fs.ReadFile(webassets.FS, name)
		if err != nil {
			return err
		}
		t, err := base.Clone()
		if err != nil {
			return err
		}
		if _, err := t.New(page).Parse(string(src)); err != nil {
			return fmt.Errorf("template %s: %w", page, err)
		}
		r.pages[page] = t
		return nil
	})
	return r, err
}

// Render writes a page. Output is buffered, so a template error produces an
// error page rather than half a document.
func (e *Env) Render(w http.ResponseWriter, r *http.Request, status int, page string, data Data) error {
	t, ok := e.render.pages[page]
	if !ok {
		return fmt.Errorf("no such template %q", page)
	}
	full := Data{
		"User":      UserFrom(r.Context()),
		"SiteTitle": e.SiteTitle(r.Context()),
		"CSRF":      CSRFToken(r),
		"Query":     r.URL.Query(),
		"Error":     "",
	}
	for k, v := range data {
		full[k] = v
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "base.html", full); err != nil {
		return fmt.Errorf("rendering %s: %w", page, err)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w) // a write failure means the client has gone
	return nil
}

// JSON writes v as a JSON response.
func JSON(w http.ResponseWriter, status int, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
	return nil
}
