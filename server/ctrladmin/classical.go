package ctrladmin

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"go.senan.xyz/gonic/classical"
)

// ServeClassical is the part of the home page that main.js keeps up to date
func (c *Controller) ServeClassical(r *http.Request) *Response {
	progress, err := c.classical.Progress(r.Context())
	if err != nil {
		return &Response{code: 500, err: fmt.Sprintf("error getting progress of classical music: %v", err)}
	}
	return &Response{template: "classical", data: &templateData{Classical: progress}}
}

type composerGroup struct {
	Title     string
	Composers []*classical.Composer
}

func (c *Controller) ServeComposers(r *http.Request) *Response {
	composers, err := c.classical.Composers(r.Context())
	if err != nil {
		return &Response{code: 500, err: fmt.Sprintf("error getting composers: %v", err)}
	}
	groups := []composerGroup{{Title: "hard to tell, please decide"}, {Title: "classical"}, {Title: "not classical"}}
	for _, composer := range composers {
		i := 2
		if composer.Unsure {
			i = 0
		} else if composer.Classical {
			i = 1
		}
		groups[i].Composers = append(groups[i].Composers, composer)
	}
	return &Response{template: "composers.tmpl", data: &templateData{Composers: groups}}
}

// ServeSetComposerDo says whether someone is a classical composer, or leaves it to gonic
func (c *Controller) ServeSetComposerDo(r *http.Request) *Response {
	id, err := strconv.Atoi(r.URL.Query().Get("id"))
	if err != nil {
		return &Response{code: 400, err: "please provide a valid id"}
	}
	var classical *bool
	switch r.FormValue("classical") {
	case "yes":
		classical = new(true)
	case "no":
		classical = new(false)
	}
	if err := c.classical.SetManual(r.Context(), id, classical); err != nil {
		return &Response{redirect: "/admin/composers", flashW: []string{fmt.Sprintf("couldn't save: %v", err)}}
	}
	return &Response{redirect: "/admin/composers"}
}

func (c *Controller) ServeAddComposerDo(r *http.Request) *Response {
	name := strings.TrimSpace(r.FormValue("name"))
	found, err := c.classical.AddComposer(r.Context(), name)
	switch {
	case err != nil:
		return &Response{redirect: "/admin/composers", flashW: []string{fmt.Sprintf("couldn't add %q: %v", name, err)}}
	case !found:
		return &Response{redirect: "/admin/composers", flashW: []string{fmt.Sprintf("no composer %q with an id from musicbrainz in the library", name)}}
	default:
		return &Response{redirect: "/admin/composers", flashN: []string{fmt.Sprintf("looking for the works of %s", name)}}
	}
}
