// qrgo: QR codes with a custom icon, redirects and per-code scan statistics.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	_ "embed"
	"html/template"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	qrcode "github.com/skip2/go-qrcode"
	_ "modernc.org/sqlite"
)

//go:embed index.html
var page string

var (
	tmpl   = template.Must(template.New("").Parse(page))
	slugRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)
)

const schema = `
CREATE TABLE IF NOT EXISTS codes(
  slug TEXT PRIMARY KEY, name TEXT NOT NULL, target TEXT NOT NULL, icon BLOB);
CREATE TABLE IF NOT EXISTS scans(
  slug TEXT NOT NULL REFERENCES codes(slug) ON DELETE CASCADE,
  at INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS scans_slug ON scans(slug, at);`

type app struct {
	db   *sql.DB
	base string
}

type day struct {
	Date  string
	Count int
	Pct   int
}

type code struct {
	Slug, Name, Target, Link string
	Total, Recent            int
	Days                     []day
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	db, err := sql.Open("sqlite", "file:"+env("QR_DB", "qr.db")+
		"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err == nil {
		_, err = db.Exec(schema)
	}
	if err != nil {
		slog.Error("database", "err", err)
		os.Exit(1)
	}
	a := &app{db, strings.TrimRight(env("QR_BASE_URL", "http://localhost:8080"), "/")}

		password := os.Getenv("QR_PASSWORD")
	if password == "" {
		slog.Error("QR_PASSWORD is not set")
		os.Exit(1)
	}

	r := chi.NewRouter()
	r.Get("/r/{slug}", a.redirect) // public
	r.Group(func(r chi.Router) {   // password protected
		r.Use(requirePassword(password))
		r.Get("/", a.index)
		r.Get("/stats/{slug}", a.statsView)
		r.Get("/qr/{slug}.png", a.image)
		r.Post("/codes", a.create)
		r.Post("/codes/{slug}", a.update)
		r.Post("/codes/{slug}/delete", a.remove)
	})

	srv := &http.Server{
		Addr:              env("QR_ADDR", ":") + env("QR_PORT", "8080"),
		Handler:           http.NewCrossOriginProtection().Handler(r),
		ReadHeaderTimeout: 5 * time.Second,
	}
	slog.Info("listening", "addr", srv.Addr, "base", a.base)
	slog.Error("server stopped", "err", srv.ListenAndServe())
}

func requirePassword(password string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, given, ok := r.BasicAuth()
			if !ok || subtle.ConstantTimeCompare([]byte(given), []byte(password)) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="qrgo", charset="UTF-8"`)
				http.Error(w, "password required", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (a *app) fail(w http.ResponseWriter, err error) {
	slog.Error("request", "err", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

func (a *app) redirect(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	var target string
	if err := a.db.QueryRow(`SELECT target FROM codes WHERE slug=?`, slug).Scan(&target); err != nil {
		http.NotFound(w, r)
		return
	}
	if _, err := a.db.Exec(`INSERT INTO scans VALUES(?,?)`, slug, time.Now().Unix()); err != nil {
		slog.Error("count scan", "slug", slug, "err", err) // still redirect
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target, http.StatusFound)
}

func (a *app) index(w http.ResponseWriter, r *http.Request) {
	rows, err := a.db.Query(`SELECT c.slug, c.name, c.target, COUNT(s.at)
		FROM codes c LEFT JOIN scans s ON s.slug=c.slug
		GROUP BY c.slug ORDER BY c.name`)
	if err != nil {
		a.fail(w, err)
		return
	}
	defer rows.Close()
	var codes []*code
	for rows.Next() {
		c := &code{}
		if err := rows.Scan(&c.Slug, &c.Name, &c.Target, &c.Total); err != nil {
			a.fail(w, err)
			return
		}
		c.Link = a.base + "/r/" + c.Slug
		codes = append(codes, c)
	}
	rows.Close()
	for _, c := range codes {
		if err := a.stats(c); err != nil {
			a.fail(w, err)
			return
		}
	}
	if err := tmpl.Execute(w, codes); err != nil {
		slog.Error("template", "err", err)
	}
}

// stats fills in the last 30 days (UTC).
func (a *app) stats(c *code) error {
	start := time.Now().UTC().AddDate(0, 0, -29).Truncate(24 * time.Hour)
	rows, err := a.db.Query(`SELECT date(at,'unixepoch'), COUNT(*) FROM scans
		WHERE slug=? AND at>=? GROUP BY 1`, c.Slug, start.Unix())
	if err != nil {
		return err
	}
	defer rows.Close()
	counts, highest := map[string]int{}, 1
	for rows.Next() {
		var d string
		var n int
		if err := rows.Scan(&d, &n); err != nil {
			return err
		}
		counts[d], highest = n, max(highest, n)
		c.Recent += n
	}
	for i := range 30 {
		d := start.AddDate(0, 0, i).Format(time.DateOnly)
		c.Days = append(c.Days, day{d, counts[d], counts[d] * 100 / highest})
	}
	return rows.Err()
}

func validTarget(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func (a *app) create(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	if err := r.ParseMultipartForm(2 << 20); err != nil {
		http.Error(w, "upload too large or invalid", http.StatusBadRequest)
		return
	}
	name, target, slug := r.FormValue("name"), r.FormValue("target"), r.FormValue("slug")
	if slug == "" {
		slug = strings.ToLower(rand.Text()[:6])
	}
	if name == "" || !validTarget(target) || !slugRe.MatchString(slug) {
		http.Error(w, "need a name, an http(s) URL and a slug of letters, digits, - or _", http.StatusBadRequest)
		return
	}
	var icon []byte
	if f, _, err := r.FormFile("icon"); err == nil {
		defer f.Close()
		if icon, err = io.ReadAll(f); err != nil {
			a.fail(w, err)
			return
		}
		cfg, _, err := image.DecodeConfig(bytes.NewReader(icon))
		if err != nil || cfg.Width > 4096 || cfg.Height > 4096 {
			http.Error(w, "icon must be a PNG or JPEG of at most 4096 px", http.StatusBadRequest)
			return
		}
	}
	if _, err := a.db.Exec(`INSERT INTO codes VALUES(?,?,?,?)`, slug, name, target, icon); err != nil {
		http.Error(w, "could not save (slug already in use?)", http.StatusConflict)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *app) update(w http.ResponseWriter, r *http.Request) {
	target := r.FormValue("target")
	if !validTarget(target) {
		http.Error(w, "invalid URL", http.StatusBadRequest)
		return
	}
	if _, err := a.db.Exec(`UPDATE codes SET target=? WHERE slug=?`, target, chi.URLParam(r, "slug")); err != nil {
		a.fail(w, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *app) remove(w http.ResponseWriter, r *http.Request) {
	if _, err := a.db.Exec(`DELETE FROM codes WHERE slug=?`, chi.URLParam(r, "slug")); err != nil {
		a.fail(w, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *app) image(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	var icon []byte
	if err := a.db.QueryRow(`SELECT icon FROM codes WHERE slug=?`, slug).Scan(&icon); err != nil {
		http.NotFound(w, r)
		return
	}
	img, err := render(a.base+"/r/"+slug, icon)
	if err != nil {
		a.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	if err := png.Encode(w, img); err != nil {
		slog.Error("png", "err", err)
	}
}

// render draws a QR code with the icon on a white square in the middle.
// The highest error correction level makes up for the covered modules.
func render(content string, icon []byte) (image.Image, error) {
	q, err := qrcode.New(content, qrcode.Highest)
	if err != nil {
		return nil, err
	}
	const size = 1024
	out := image.NewRGBA(image.Rect(0, 0, size, size))
	draw.Draw(out, out.Bounds(), q.Image(size), image.Point{}, draw.Src)
	if len(icon) == 0 {
		return out, nil
	}
	src, _, err := image.Decode(bytes.NewReader(icon))
	if err != nil {
		return nil, err
	}
	const box, pad = size / 5, 12
	b := src.Bounds()
	longest := max(b.Dx(), b.Dy())
	wd, ht := max(1, box*b.Dx()/longest), max(1, box*b.Dy()/longest)
	small := image.NewRGBA(image.Rect(0, 0, wd, ht))
	for y := range ht {
		for x := range wd {
			small.Set(x, y, average(src, b, x, y, wd, ht))
		}
	}
	bg := image.Rect(0, 0, box+2*pad, box+2*pad).Add(image.Pt((size-box)/2-pad, (size-box)/2-pad))
	draw.Draw(out, bg, image.White, image.Point{}, draw.Src)
	at := image.Pt((size-wd)/2, (size-ht)/2)
	draw.Draw(out, small.Bounds().Add(at), small, image.Point{}, draw.Over)
	return out, nil
}

// average box-filters the source pixels that map to destination pixel (x,y).
func average(src image.Image, b image.Rectangle, x, y, wd, ht int) color.Color {
	x0, y0 := b.Min.X+x*b.Dx()/wd, b.Min.Y+y*b.Dy()/ht
	x1, y1 := max(x0+1, b.Min.X+(x+1)*b.Dx()/wd), max(y0+1, b.Min.Y+(y+1)*b.Dy()/ht)
	var r, g, bl, al, n uint64
	for sy := y0; sy < y1; sy++ {
		for sx := x0; sx < x1; sx++ {
			cr, cg, cb, ca := src.At(sx, sy).RGBA()
			r, g, bl, al, n = r+uint64(cr), g+uint64(cg), bl+uint64(cb), al+uint64(ca), n+1
		}
	}
	return color.RGBA64{uint16(r / n), uint16(g / n), uint16(bl / n), uint16(al / n)}
}
