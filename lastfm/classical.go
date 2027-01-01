package lastfm

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// what the shim knows about classical music. none of this is a method of Last.fm

type (
	// Lookup says how it went: "ok", "unknown" if there is nothing with this MBID, "working" if the answer
	// takes longer, or "failed". the last two have RetryAfter
	Lookup struct {
		Current    string `xml:"mbid,attr"` // another MBID than that of the question if MusicBrainz merged them
		Status     string `xml:"status,attr"`
		RetryAfter int    `xml:"retryafter,attr"` // seconds
		Incomplete string `xml:"incomplete,attr"` // who didn't answer, but should be asked again
	}

	Named struct {
		MBID string `xml:"mbid"`
		Name string `xml:"name"`
	}

	// ComposerInfo is the answer to composer.getInfo
	ComposerInfo struct {
		Lookup
		Named
		SortName  string   `xml:"sortname"`
		Born      string   `xml:"born"`
		Died      string   `xml:"died"`
		Classical string   `xml:"classical"` // "yes", "no" or "unsure"
		Signs     []string `xml:"sign"`      // what speaks for it
	}

	// Composer comes with their works
	Composer struct {
		Named
		Born    string   `xml:"born"`
		Died    string   `xml:"died"`
		Begin   int      `xml:"begin"` // years of the first and the last composition
		End     int      `xml:"end"`
		Periods []string `xml:"period"`
	}

	// Compositions is the answer to composer.getWorks and work.getInfo
	Compositions struct {
		Lookup
		Done       int           `xml:"done,attr"` // while working
		Total      int           `xml:"total,attr"`
		TotalPages int           `xml:"totalPages,attr"`
		Updated    int64         `xml:"updated,attr"` // unix time
		Composer   Composer      `xml:"composer"`
		Works      []Composition `xml:"work"`
	}

	// Composition is a piece, a part of one, or a collection of several
	Composition struct {
		Named
		Kind        string            `xml:"kind"` // "collection", "piece" or "movement"
		Parent      string            `xml:"parent"`
		Position    int               `xml:"position"`
		Note        string            `xml:"note"`
		English     string            `xml:"english"`
		Part        string            `xml:"part"`
		Numeral     string            `xml:"numeral"`
		Number      string            `xml:"number"`
		Set         string            `xml:"set"`
		Key         string            `xml:"key"`
		Nickname    string            `xml:"nickname"`
		Tempo       string            `xml:"tempo"`
		Opus        string            `xml:"opus"`
		Catalogue   string            `xml:"catalogue"`
		Numbers     []CatalogueNumber `xml:"numbers"`
		Form        string            `xml:"form"`
		Type        string            `xml:"type"`
		Scoring     []string          `xml:"scoring"`
		Begin       int               `xml:"begin"`
		End         int               `xml:"end"`
		Published   int               `xml:"published"`
		Premiered   int               `xml:"premiered"`
		Status      []string          `xml:"status"`
		Variant     string            `xml:"variant"`
		VariantOf   string            `xml:"variantof"`
		Arrangers   []Named           `xml:"arrangers"`
		CoComposers []Named           `xml:"cocomposers"`
		Sources     Sources           `xml:"sources"`
		Listed      bool              `xml:"listed"`
	}

	CatalogueNumber struct {
		Catalogue string `xml:"catalogue"`
		Number    string `xml:"number"`
	}

	// Sources says where the values of a Composition are from
	Sources struct {
		Key      string `xml:"key" json:"key,omitempty"`
		Form     string `xml:"form" json:"form,omitempty"`
		Scoring  string `xml:"scoring" json:"scoring,omitempty"`
		Year     string `xml:"year" json:"year,omitempty"`
		Opus     string `xml:"opus" json:"opus,omitempty"`
		Number   string `xml:"number" json:"number,omitempty"`
		Nickname string `xml:"nickname" json:"nickname,omitempty"`
	}

	// WorkDescription is the answer to work.getDescription. Text is empty if there is none
	WorkDescription struct {
		Lookup
		Text    string `xml:"text"`
		Title   string `xml:"title"`
		URL     string `xml:"url"`
		Source  string `xml:"source"`
		License string `xml:"license"`
		Work    Named  `xml:"work"` // what it is about, which can be something that the work is a part of
	}

	// Incipits is the answer to work.getIncipits
	Incipits struct {
		Updated  int64     `xml:"updated,attr"` // unix time. the same for all works
		Incipits []Incipit `xml:"incipit"`
	}

	// Incipit has the opening bars of a work. Status is "ok", "none" if there aren't any, or "unknown" if nobody
	// looked for them
	Incipit struct {
		MBID     string `xml:"mbid"`
		Status   string `xml:"status"`
		Format   string `xml:"format"` // "pae" or "mei"
		Notation string `xml:"notation"`
		Voice    string `xml:"voice"` // empty if it is the whole score
		Of       string `xml:"of"`    // if they are those of another version of the work
		Source   string `xml:"source"`
		URL      string `xml:"url"`
		License  string `xml:"license"`
	}

	// Performers is the answer to album.getPerformers
	Performers struct {
		Lookup
		Recordings []Recording `xml:"recording"`
	}

	Recording struct {
		Named
		Performers []Performer `xml:"performer"`
		Begin      string      `xml:"begin"` // dates of the recording sessions
		End        string      `xml:"end"`
		Place      string      `xml:"place"`
	}

	Performer struct {
		Named
		SortName string   `xml:"sortname"`
		Credited string   `xml:"credited"` // the name on the release, if it is another one
		Role     string   `xml:"role"`
		Plays    []string `xml:"plays"`
		Solo     bool     `xml:"solo"`
	}
)

// ComposerGetInfo returns whether an artist is a composer of classical music
func (c *Client) ComposerGetInfo(ctx context.Context, mbid string) (ComposerInfo, error) {
	resp, err := c.askShim(ctx, "composer.getInfo", url.Values{"mbid": {mbid}})
	return resp.Composer, err
}

// ComposerGetWorks returns a page of everything by a composer, starting with 1
func (c *Client) ComposerGetWorks(ctx context.Context, mbid string, page int) (Compositions, error) {
	resp, err := c.askShim(ctx, "composer.getWorks", url.Values{"mbid": {mbid}, "page": {strconv.Itoa(page)}})
	return resp.Works, err
}

// WorkGetInfo returns a composition, after everything it is a part of
func (c *Client) WorkGetInfo(ctx context.Context, mbid string) (Compositions, error) {
	resp, err := c.askShim(ctx, "work.getInfo", url.Values{"mbid": {mbid}})
	return resp.Works, err
}

func (c *Client) WorkGetDescription(ctx context.Context, mbid string) (WorkDescription, error) {
	resp, err := c.askShimNow(ctx, "work.getDescription", url.Values{"mbid": {mbid}})
	return resp.Description, err
}

// MaxIncipits is how many works WorkGetIncipits takes
const MaxIncipits = 100

// WorkGetIncipits returns the opening bars of each of these works
func (c *Client) WorkGetIncipits(ctx context.Context, mbids []string) (Incipits, error) {
	resp, err := c.askShim(ctx, "work.getIncipits", url.Values{"mbid": {strings.Join(mbids, ",")}})
	return resp.Incipits, err
}

// AlbumGetPerformers returns who plays on each recording of a release
func (c *Client) AlbumGetPerformers(ctx context.Context, mbid string) (Performers, error) {
	resp, err := c.askShim(ctx, "album.getPerformers", url.Values{"mbid": {mbid}})
	return resp.Performers, err
}

func (c *Client) askShim(ctx context.Context, method string, params url.Values) (LastFM, error) {
	if err := c.Limiter.Wait(ctx); err != nil {
		return LastFM{}, fmt.Errorf("rate limit: %w", err)
	}
	return c.askShimNow(ctx, method, params)
}

// askShimNow is for what someone is waiting for. the rate limit is for Last.fm, and work in the background uses it up
func (c *Client) askShimNow(ctx context.Context, method string, params url.Values) (LastFM, error) {
	apiKey, _, _, err := c.settings()
	if err != nil {
		return LastFM{}, fmt.Errorf("get settings: %w", err)
	}
	params.Set("method", method)
	params.Set("api_key", apiKey)
	resp, err := c.send(ctx, http.MethodGet, params)
	if err != nil {
		return LastFM{}, fmt.Errorf("make request: %w", err)
	}
	return resp, nil
}
