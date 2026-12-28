package main

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"time"
	_ "time/tzdata" // the Alpine image has no time zone database

	"github.com/go-chi/chi/v5"
)

//go:embed stats.html
var statsPage string

var statsTmpl = template.Must(template.New("").Parse(statsPage))

type bar struct {
	Label string
	Count int
	Pct   int
}

type statsData struct {
	Slug, Name, From, To, By string
	Total, Max               int
	Bars                     []bar
	Recent                   []string
	Last                     string
}

// statsView shows the scans of one code between two dates, in Dutch local time.
func (a *app) statsView(w http.ResponseWriter, r *http.Request) {
	loc, err := time.LoadLocation("Europe/Amsterdam")
	if err != nil {
		a.fail(w, err)
		return
	}
	d := statsData{Slug: chi.URLParam(r, "slug"), By: r.FormValue("by")}
	err = a.db.QueryRow(`SELECT name FROM codes WHERE slug=?`, d.Slug).Scan(&d.Name)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		a.fail(w, err)
		return
	}

	now := time.Now().In(loc)
	date := func(key string, def time.Time) time.Time {
		if t, err := time.ParseInLocation(time.DateOnly, r.FormValue(key), loc); err == nil {
			return t
		}
		return time.Date(def.Year(), def.Month(), def.Day(), 0, 0, 0, 0, loc)
	}
	from, to := date("from", now.AddDate(0, 0, -29)), date("to", now)
	if to.Before(from) || to.After(from.AddDate(3, 0, 0)) {
		http.Error(w, "choose a period of at most 3 years", http.StatusBadRequest)
		return
	}
	d.From, d.To = from.Format(time.DateOnly), to.Format(time.DateOnly)

	// Create all bars first, so that periods without scans show up too.
	index := map[string]int{}
	add := func(label string) {
		if _, ok := index[label]; !ok {
			index[label] = len(d.Bars)
			d.Bars = append(d.Bars, bar{Label: label})
		}
	}
	var label func(time.Time) string
	switch d.By {
	case "hour":
		label = func(t time.Time) string { return fmt.Sprintf("%02d:00", t.Hour()) }
		for h := range 24 {
			add(fmt.Sprintf("%02d:00", h))
		}
	case "month":
		label = func(t time.Time) string { return t.Format("2006-01") }
	default:
		d.By = "day"
		label = func(t time.Time) string { return t.Format(time.DateOnly) }
	}
	if d.By != "hour" {
		for t := from; !t.After(to); t = t.AddDate(0, 0, 1) {
			add(label(t))
		}
	}

	rows, err := a.db.Query(`SELECT at FROM scans WHERE slug=? AND at>=? AND at<? ORDER BY at DESC`,
		d.Slug, from.Unix(), to.AddDate(0, 0, 1).Unix())
	if err != nil {
		a.fail(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var at int64
		if err := rows.Scan(&at); err != nil {
			a.fail(w, err)
			return
		}
		t := time.Unix(at, 0).In(loc)
		if i, ok := index[label(t)]; ok {
			d.Bars[i].Count++
			d.Max = max(d.Max, d.Bars[i].Count)
		}
		d.Total++
		if len(d.Recent) < 50 {
			d.Recent = append(d.Recent, t.Format("Mon 2 Jan 2006, 15:04:05"))
		}
	}
	if err := rows.Err(); err != nil {
		a.fail(w, err)
		return
	}
	for i := range d.Bars {
		d.Bars[i].Pct = d.Bars[i].Count * 100 / max(d.Max, 1)
	}
	d.Last = d.Bars[len(d.Bars)-1].Label
	if err := statsTmpl.Execute(w, d); err != nil {
		slog.Error("template", "err", err)
	}
}
