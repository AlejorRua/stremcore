package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

// cinehax-bulk es la version resumible/masiva de cinehax-link: recorre TODO el catalogo
// (movies/ + series/) buscando en cinehaxplus.com el titulo de cada item que todavia no tiene
// "cinehax_slug", y le guarda el slug igual que cinehax-link (mismo cinehaxFindSlug +
// cinehaxHasEmbed, misma escritura atomica). Pensado para correr una vez al dia desde Actions
// sin agotar el timeout del runner ni golpear cinehaxplus.com de mas: un solo item a la vez,
// con una pausa minima entre cada request, y un limite de intentos NUEVOS por corrida.
//
// Para no volver a pegarle a cinehaxplus.com por titulos que ya sabemos que no tiene, se guarda
// un estado chico (cinehax_bulk_state.json) con los items donde se busco y NO hubo coincidencia
// ("miss" real, no un error de red). Un miss se saltea hasta que pasen cinehaxBulkRecheckWindow
// (cinehaxplus.com va sumando titulos). Un error de red no se guarda en el estado: se reintenta
// solo en la proxima corrida.

const cinehaxBulkRecheckWindow = 30 * 24 * time.Hour

type cinehaxBulkStateEntry struct {
	TriedAt string `json:"triedAt"`
	Found   bool   `json:"found"`
}

type cinehaxBulkState struct {
	Items map[string]cinehaxBulkStateEntry `json:"items"`
}

func loadCinehaxBulkState(path string) cinehaxBulkState {
	state := cinehaxBulkState{Items: map[string]cinehaxBulkStateEntry{}}
	data, err := os.ReadFile(path)
	if err != nil {
		return state
	}
	var loaded cinehaxBulkState
	if err := json.Unmarshal(data, &loaded); err != nil {
		log.Printf("[cinehax-bulk] estado en %s no se pudo leer (%v); se arranca de cero", path, err)
		return state
	}
	if loaded.Items == nil {
		loaded.Items = map[string]cinehaxBulkStateEntry{}
	}
	return loaded
}

// cinehaxBulkItem es la vista comun de un item de movies/ o series/ que necesitamos para decidir
// si corresponde buscarlo y donde escribir el resultado.
type cinehaxBulkItem struct {
	id          int
	isSeries    bool
	titulo      string
	releaseDate string
	cinehaxSlug string
	addedAt     string
}

func (it cinehaxBulkItem) stateKey() string {
	kind := "movie"
	if it.isSeries {
		kind = "series"
	}
	return kind + ":" + strconv.Itoa(it.id)
}

func (it cinehaxBulkItem) wantType() string {
	if it.isSeries {
		return "serie"
	}
	return "pelicula"
}

func (it cinehaxBulkItem) jsonPath(root string) string {
	if it.isSeries {
		return filepath.Join(root, "series", strconv.Itoa(it.id)+".json")
	}
	return filepath.Join(root, "movies", strconv.Itoa(it.id)+".json")
}

func runCinehaxBulk(args []string) int {
	fs := flag.NewFlagSet("cinehax-bulk", flag.ExitOnError)
	rootDefault := exportRootDir()
	root := fs.String("root", envString("CINEHAX_BULK_ROOT", rootDefault), "raiz del repositorio (con movies/ y series/)")
	limit := fs.Int("limit", 250, "maximo de intentos NUEVOS (busquedas que terminan en hallazgo o miss) por corrida")
	sleepMs := fs.Int("sleep-ms", 1200, "pausa minima en milisegundos entre requests a cinehaxplus.com")
	statePath := fs.String("state", "", "archivo de estado (default: <root>/state/cinehax_bulk_state.json)")
	dryRun := fs.Bool("dry-run", false, "no escribe nada (ni catalogo ni estado), solo muestra que haria")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *statePath == "" {
		*statePath = filepath.Join(*root, "state", "cinehax_bulk_state.json")
	}
	if *limit <= 0 {
		*limit = 250
	}
	if *sleepMs < 0 {
		*sleepMs = 0
	}

	catalog, err := loadJSONCatalogIndex(*root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "no se pudo leer movies/ ni series/ dentro de --root:", err)
		return 1
	}

	items := make([]cinehaxBulkItem, 0, len(catalog.movies)+len(catalog.series))
	for _, entry := range catalog.movies {
		items = append(items, cinehaxBulkItem{
			id: entry.ID, isSeries: false, titulo: entry.Titulo,
			releaseDate: entry.ReleaseDate, cinehaxSlug: entry.CinehaxSlug, addedAt: entry.AddedAt,
		})
	}
	for _, entry := range catalog.series {
		items = append(items, cinehaxBulkItem{
			id: entry.ID, isSeries: true, titulo: entry.Titulo,
			releaseDate: entry.ReleaseDate, cinehaxSlug: entry.CinehaxSlug, addedAt: entry.AddedAt,
		})
	}
	sortCinehaxBulkItems(items)

	state := loadCinehaxBulkState(*statePath)
	now := time.Now().UTC()

	totalScanned := len(items)
	attempted := 0
	found := 0
	notFoundNew := 0
	errorsCount := 0
	skippedAlreadySlugged := 0
	skippedRecentMiss := 0
	skippedLimitReached := 0
	stateDirty := false
	networkCalls := 0

	sleepIfNeeded := func() {
		if networkCalls > 0 && *sleepMs > 0 {
			time.Sleep(time.Duration(*sleepMs) * time.Millisecond)
		}
		networkCalls++
	}

	for _, item := range items {
		if item.cinehaxSlug != "" {
			skippedAlreadySlugged++
			continue
		}

		key := item.stateKey()
		if rec, ok := state.Items[key]; ok && !rec.Found {
			if triedAt, perr := time.Parse(time.RFC3339, rec.TriedAt); perr == nil && now.Sub(triedAt) < cinehaxBulkRecheckWindow {
				skippedRecentMiss++
				continue
			}
		}

		if attempted >= *limit {
			skippedLimitReached++
			continue
		}

		year := yearOf(item.releaseDate)
		wantType := item.wantType()

		sleepIfNeeded()
		slug, ferr := cinehaxFindSlug(item.titulo, wantType, year)
		if ferr != nil {
			errorsCount++
			log.Printf("[cinehax-bulk] error buscando %q (%s %d): %v", item.titulo, wantType, item.id, ferr)
			continue
		}

		if slug == "" {
			attempted++
			notFoundNew++
			log.Printf("[cinehax-bulk] sin coincidencia en cinehaxplus.com: %q%s", item.titulo, cinehaxYearSuffix(year))
			if !*dryRun {
				state.Items[key] = cinehaxBulkStateEntry{TriedAt: now.Format(time.RFC3339), Found: false}
				stateDirty = true
			}
			continue
		}

		watchPath := "/pelicula/" + slug
		checkPath := watchPath
		if item.isSeries {
			watchPath = "/serie/" + slug
			// La ficha de una serie no siempre muestra data-embed (depende del titulo): se
			// comprueba el primer episodio de la primera temporada, que si existe el titulo
			// siempre lo tiene.
			checkPath = watchPath + "/temporada/1/episodio/1"
		}
		sleepIfNeeded()
		hasEmbed, herr := cinehaxHasEmbed(checkPath)
		if herr != nil {
			errorsCount++
			log.Printf("[cinehax-bulk] error comprobando ficha cinehaxplus.com%s: %v", checkPath, herr)
			continue
		}

		attempted++
		if !hasEmbed {
			notFoundNew++
			log.Printf("[cinehax-bulk] cinehaxplus.com%s no tiene reproductor, se descarta: %q", watchPath, item.titulo)
			if !*dryRun {
				state.Items[key] = cinehaxBulkStateEntry{TriedAt: now.Format(time.RFC3339), Found: false}
				stateDirty = true
			}
			continue
		}

		found++
		log.Printf("[cinehax-bulk] encontrado cinehaxplus.com%s para %q (%s %d)", watchPath, item.titulo, wantType, item.id)
		if *dryRun {
			continue
		}
		if err := writeCinehaxBulkSlug(*root, item, slug); err != nil {
			errorsCount++
			log.Printf("[cinehax-bulk] error escribiendo slug de %q (%s %d): %v", item.titulo, wantType, item.id, err)
			continue
		}
	}

	if !*dryRun && stateDirty {
		if err := writeJSONAtomic(*statePath, state); err != nil {
			fmt.Fprintln(os.Stderr, "error guardando el estado:", err)
			return 1
		}
	}

	remainingUnprocessedTotal := totalScanned - skippedAlreadySlugged - found

	fmt.Printf(
		"cinehax-bulk: escaneados=%d intentados=%d encontrados=%d sin-coincidencia-nuevos=%d "+
			"ya-tenian-slug=%d saltados-por-miss-reciente=%d saltados-por-limite=%d errores=%d restantes-sin-slug=%d\n",
		totalScanned, attempted, found, notFoundNew,
		skippedAlreadySlugged, skippedRecentMiss, skippedLimitReached, errorsCount, remainingUnprocessedTotal,
	)
	if *dryRun {
		fmt.Println("(dry-run, no se escribio nada)")
	}
	return 0
}

// sortCinehaxBulkItems ordena por added_at descendente (mas nuevo primero); los items sin
// added_at valido quedan al final, conservando entre si el orden de enumeracion original
// (orden estable), igual que pide la tarea.
func sortCinehaxBulkItems(items []cinehaxBulkItem) {
	sort.SliceStable(items, func(i, j int) bool {
		ti, oki := time.Parse(time.RFC3339, items[i].addedAt)
		tj, okj := time.Parse(time.RFC3339, items[j].addedAt)
		iok := oki == nil
		jok := okj == nil
		if iok && jok {
			return ti.After(tj)
		}
		if iok != jok {
			return iok
		}
		return false
	})
}

func writeCinehaxBulkSlug(root string, item cinehaxBulkItem, slug string) error {
	path := item.jsonPath(root)
	if item.isSeries {
		var entry repoCatalogEntry
		if err := readJSONFile(path, &entry); err != nil {
			return err
		}
		entry.CinehaxSlug = slug
		return writeJSONAtomic(path, entry)
	}
	var detail repoMovieDetail
	if err := readJSONFile(path, &detail); err != nil {
		return err
	}
	detail.CinehaxSlug = slug
	return writeJSONAtomic(path, detail)
}
