package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// cinehax-link busca en cinehaxplus.com el titulo de UN item ya existente en el catalogo (por su
// id) y le guarda el "cinehax_slug" (campo nuevo en repoCatalogEntry, compartido por movies/series).
// No toca servidores ni episodios: ese slug es lo unico que necesita el resolver en vivo de la app
// (ArgentumVodClient.cineHaxLiveTargetForPlayback / CineHaxResolver) para armar la URL de la ficha
// (cinehaxplus.com/pelicula/<slug> o /serie/<slug>) y desde ahi sacar un token fresco en cada
// reproduccion - por eso alcanza con guardar el slug una sola vez, no hace falta re-correr esto
// salvo que cinehaxplus.com cambie el slug de ese titulo.
const cinehaxBase = "https://cinehaxplus.com"
const cinehaxUA = "Mozilla/5.0 (Linux; Android 10) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120 Safari/537.36"

func runCinehaxLink(args []string) int {
	fs := flag.NewFlagSet("cinehax-link", flag.ExitOnError)
	root := fs.String("root", ".", "raiz del repositorio (con movies/ y series/)")
	idFlag := fs.Int("id", 0, "id del catalogo (pelicula o serie) a vincular")
	slugFlag := fs.String("slug", "", "slug de cinehaxplus.com a forzar (si no, se busca por titulo)")
	dryRun := fs.Bool("dry-run", false, "no escribe nada, solo muestra que encontraria")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *idFlag == 0 {
		fmt.Fprintln(os.Stderr, "falta --id")
		return 1
	}

	moviePath := filepath.Join(*root, "movies", strconv.Itoa(*idFlag)+".json")
	seriesPath := filepath.Join(*root, "series", strconv.Itoa(*idFlag)+".json")
	isSeries := false
	path := moviePath
	if fileExistsFlix(seriesPath) {
		isSeries = true
		path = seriesPath
	} else if !fileExistsFlix(moviePath) {
		fmt.Fprintln(os.Stderr, "no se encontro ese id en movies/ ni series/ dentro de --root")
		return 1
	}

	var movieDetail repoMovieDetail
	var entry repoCatalogEntry
	if isSeries {
		if err := readJSONFile(path, &entry); err != nil {
			fmt.Fprintln(os.Stderr, "no se pudo leer el catalogo existente:", err)
			return 1
		}
	} else {
		if err := readJSONFile(path, &movieDetail); err != nil {
			fmt.Fprintln(os.Stderr, "no se pudo leer el catalogo existente:", err)
			return 1
		}
		entry = movieDetail.repoCatalogEntry
	}

	wantType := "pelicula"
	if isSeries {
		wantType = "serie"
	}
	year := ""
	if len(entry.ReleaseDate) >= 4 {
		year = entry.ReleaseDate[:4]
	}

	slug := strings.TrimSpace(*slugFlag)
	if slug == "" {
		found, err := cinehaxFindSlug(entry.Titulo, wantType, year)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error buscando en cinehaxplus.com:", err)
			return 1
		}
		if found == "" {
			fmt.Fprintln(os.Stderr, "cinehaxplus.com no tiene un resultado que coincida con \""+entry.Titulo+"\""+cinehaxYearSuffix(year))
			return 1
		}
		slug = found
	}

	watchPath := "/pelicula/" + slug
	checkPath := watchPath
	if isSeries {
		watchPath = "/serie/" + slug
		// La ficha de una serie nunca tiene data-embed (eso vive en cada episodio): se
		// comprueba el primer episodio de la primera temporada como representante del resto.
		checkPath = watchPath + "/temporada/1/episodio/1"
	}
	hasEmbed, err := cinehaxHasEmbed(checkPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error comprobando la ficha en cinehaxplus.com:", err)
		return 1
	}
	if !hasEmbed {
		fmt.Fprintln(os.Stderr, "cinehaxplus.com"+checkPath+" no tiene reproductor (titulo sin copia alli)")
		return 1
	}

	fmt.Println("Encontrado: cinehaxplus.com" + watchPath)
	if *dryRun {
		fmt.Println("(dry-run, no se escribio nada)")
		return 0
	}

	if isSeries {
		entry.CinehaxSlug = slug
		if err := writeJSONAtomic(path, entry); err != nil {
			fmt.Fprintln(os.Stderr, "error escribiendo:", err)
			return 1
		}
	} else {
		movieDetail.CinehaxSlug = slug
		if err := writeJSONAtomic(path, movieDetail); err != nil {
			fmt.Fprintln(os.Stderr, "error escribiendo:", err)
			return 1
		}
	}
	fmt.Println("Listo:", path)
	return 0
}

func cinehaxYearSuffix(year string) string {
	if year == "" {
		return ""
	}
	return " (" + year + ")"
}

// Cada resultado de /search es un <a class="pc" href="/serie/<slug>"> o /pelicula/<slug>, con el
// titulo en <span class="pc-t"> y el anio como primer <span> dentro de <span class="pc-m">.
var cinehaxResultPattern = regexp.MustCompile(`(?s)<a class="pc" href="/(serie|pelicula)/([a-z0-9-]+)">.*?<span class="pc-t">([^<]*)</span><span class="pc-m"><span>(\d{4})</span>`)

func cinehaxFindSlug(title, wantType, wantYear string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, cinehaxBase+"/search?q="+url.QueryEscape(title), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", cinehaxUA)
	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", err
	}
	matches := cinehaxResultPattern.FindAllStringSubmatch(string(body), -1)
	normalizedWant := normalizeCinehaxTitle(title)
	fallback := ""
	for _, m := range matches {
		resultType, slug, resultTitle, resultYear := m[1], m[2], decodeCinehaxEntities(m[3]), m[4]
		if resultType != wantType {
			continue
		}
		if normalizeCinehaxTitle(resultTitle) != normalizedWant {
			continue
		}
		if wantYear == "" || resultYear == wantYear {
			return slug, nil
		}
		if fallback == "" {
			fallback = slug
		}
	}
	return fallback, nil
}

func normalizeCinehaxTitle(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	replacer := strings.NewReplacer(
		"á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u", "ñ", "n",
		"Á", "a", "É", "e", "Í", "i", "Ó", "o", "Ú", "u", "Ñ", "n",
	)
	s = replacer.Replace(s)
	s = regexp.MustCompile(`\s+`).ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func decodeCinehaxEntities(s string) string {
	replacer := strings.NewReplacer("&quot;", "\"", "&#39;", "'", "&amp;", "&", "&lt;", "<", "&gt;", ">")
	return replacer.Replace(s)
}

func cinehaxHasEmbed(path string) (bool, error) {
	req, err := http.NewRequest(http.MethodGet, cinehaxBase+path, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", cinehaxUA)
	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return false, err
	}
	return strings.Contains(string(body), `data-embed="`), nil
}
