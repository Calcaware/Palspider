package engine

import (
	"context"
	"encoding/json"
	"log"
	"math/rand/v2"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/calcaware/palspider/crawler"
	"github.com/calcaware/palspider/indexer"
	"github.com/calcaware/palspider/peer"
	"github.com/calcaware/palspider/searcher"
	"github.com/calcaware/palspider/store"
	"github.com/calcaware/palspider/trie"
)

const (
	// peerSearchTimeout bounds each individual peer request; peerSearchBudget
	// bounds the total time a search may spend waiting on peers.
	peerSearchTimeout = 1500 * time.Millisecond
	peerSearchBudget  = 2 * time.Second

	// maxRetries is how often a URL that failed with a transient error is
	// fetched again before the crawler gives up on it.
	maxRetries = 3

	// defaultRetryWindow is the base wait before a failed URL is fetched
	// again. The wait grows with every attempt so a host that stays down is
	// not hammered.
	defaultRetryWindow = time.Hour

	// retryJitterPercent is how far a retry wait may drift from its base
	// window in either direction. The spread keeps a group of workers from
	// hitting a recovered host all at once.
	retryJitterPercent = 10

	// priorityQueueSize bounds the channel that carries URLs an operator
	// asked the crawler to fetch next. It is small next to the main frontier
	// because only interactive actions use it.
	priorityQueueSize = 10000

	// maxURLDrops is how many recent single URL drops stay available for an
	// undo. Older drops are forgotten so neither the engine nor the database
	// grows without bound as operators work through a messy crawl.
	maxURLDrops = 100
)

// EnvRetryDelay names the variable that sets how long the crawler waits
// before it fetches a failed URL again. The value is a number of seconds and
// defaults to one hour.
const EnvRetryDelay = "PALSPIDER_RETRY_DELAY"

// EnvRetryBudgetPerHost names the variable that caps how many failed URLs from
// one host may wait on a retry at the same time. The value is a count and
// defaults to defaultRetryBudgetPerHost; zero or a negative value means
// unlimited.
const EnvRetryBudgetPerHost = "PALSPIDER_RETRY_BUDGET_PER_HOST"

// defaultRetryBudgetPerHost keeps one unreachable site from filling the
// frontier with parked retries while still leaving room for a site that had a
// short outage to recover.
const defaultRetryBudgetPerHost = 32

// retryWindowFromEnv reads the retry window from the environment. A missing,
// unparsable, or non-positive value falls back to the default.
func retryWindowFromEnv() time.Duration {
	value := strings.TrimSpace(os.Getenv(EnvRetryDelay))
	if value == "" {
		return defaultRetryWindow
	}
	seconds, err := strconv.Atoi(value)
	if err != nil || seconds <= 0 {
		return defaultRetryWindow
	}
	return time.Duration(seconds) * time.Second
}

// retryBudgetFromEnv reads the per-host retry budget from the environment. A
// missing or unparsable value falls back to the default; zero or a negative
// value disables the budget.
func retryBudgetFromEnv() int {
	value := strings.TrimSpace(os.Getenv(EnvRetryBudgetPerHost))
	if value == "" {
		return defaultRetryBudgetPerHost
	}
	budget, err := strconv.Atoi(value)
	if err != nil {
		return defaultRetryBudgetPerHost
	}
	return budget
}

type crawlItem struct {
	url   string
	depth int
}

type Engine struct {
	Indexer   *indexer.Indexer
	Trie      *trie.Trie
	Searcher  *searcher.Searcher
	LinkStore *indexer.LinkStore
	Peers     *peer.PeerManager
	Store     *store.Store
	limiter   *crawler.RateLimiter

	workers      int
	maxDepth     int
	maxPages     int
	maxPerHost   int
	retryWindow  time.Duration
	retryBudget  int
	urlChan      chan crawlItem
	priorityChan chan crawlItem
	visited      map[string]struct{}
	fpSeen       map[string]struct{}
	pending      map[string]int
	retryCounts  map[string]int
	retryAt      map[string]time.Time
	hostRetries  map[string]int
	queueGen     uint64
	hostStats    map[string]HostStat
	hostDocs     map[string]int
	lastDrop     *droppedBatch
	lastURLDrop  *droppedBatch
	paused       bool
	resumeCh     chan struct{}
	mu           sync.Mutex
	wg           sync.WaitGroup
	active       int32
	cancel       context.CancelFunc
	queueSize    int32
}

type HostStat struct {
	Requests  int    `json:"requests"`
	Successes int    `json:"successes"`
	Failures  int    `json:"failures"`
	LastError string `json:"lastError,omitempty"`
	LastSeen  string `json:"lastSeen,omitempty"`
}

type Stats struct {
	Documents int                 `json:"documents"`
	Terms     int                 `json:"terms"`
	Visited   int                 `json:"visited"`
	QueueSize int32               `json:"queueSize"`
	Active    int32               `json:"active"`
	Paused    bool                `json:"paused"`
	HostStats map[string]HostStat `json:"hostStats"`
}

type RetryStatus struct {
	URL     string `json:"url"`
	Host    string `json:"host"`
	RetryAt string `json:"retryAt"`
	In      int64  `json:"inSeconds"`
}

// QueueItem is one URL waiting in the crawl frontier. Status is "queued"
// while the URL sits on the worker channel and "retrying" while it waits for
// its retry window to open.
type QueueItem struct {
	URL     string `json:"url"`
	Host    string `json:"host"`
	Depth   int    `json:"depth"`
	Status  string `json:"status"`
	RetryAt string `json:"retryAt,omitempty"`
	In      int64  `json:"inSeconds,omitempty"`
}

// QueueHost counts the frontier entries for one host.
type QueueHost struct {
	Queued   int `json:"queued"`
	Retrying int `json:"retrying"`
}

// QueueSnapshot is a point in time view of the crawl frontier. Hosts covers
// every host in the filtered snapshot, including entries outside the returned
// page, so callers can see the backlog without reading every item. LastDrop
// and LastURLDrop describe the bulk and single drops that can still be undone.
// URLDrops is one page of the recent single drops, paged independently from
// Items.
type QueueSnapshot struct {
	QueueSize             int                  `json:"queueSize"`
	Total                 int                  `json:"total"`
	Queued                int                  `json:"queued"`
	Retrying              int                  `json:"retrying"`
	Offset                int                  `json:"offset"`
	Limit                 int                  `json:"limit"`
	Hosts                 map[string]QueueHost `json:"hosts"`
	LastDrop              *DroppedBatch        `json:"lastDrop,omitempty"`
	LastURLDrop           *DroppedURL          `json:"lastUrlDrop,omitempty"`
	URLDrops              []DroppedURL         `json:"urlDrops,omitempty"`
	URLDropsTotal         int                  `json:"urlDropsTotal"`
	URLDropsFilteredTotal int                  `json:"urlDropsFilteredTotal"`
	URLDropsOffset        int                  `json:"urlDropsOffset"`
	URLDropsLimit         int                  `json:"urlDropsLimit"`
	Items                 []QueueItem          `json:"items"`
}

// DroppedBatch describes the URLs removed by the most recent non-empty bulk
// frontier drop. The batch stays available until it is undone or the queue is
// cleared, so an operator can restore it without requeueing each URL.
type DroppedBatch struct {
	Host string `json:"host"`
	URLs int    `json:"urls"`
	At   string `json:"at"`
}

// DroppedURL describes a URL removed by a single frontier drop. Recent drops
// stay available until they are undone, discarded, or the queue is cleared,
// so an operator can restore one without a full requeue.
type DroppedURL struct {
	URL string `json:"url"`
	At  string `json:"at"`
}

type droppedURL struct {
	url        string
	depth      int
	retryAt    time.Time
	retryCount int
	at         time.Time
}

type droppedBatch struct {
	host  string
	at    time.Time
	items []droppedURL
}

// persistedDrop is the on-disk shape of a bulk frontier drop. The fields are
// exported so encoding/json can read the batch back after a restart.
type persistedDrop struct {
	Host  string             `json:"host"`
	At    time.Time          `json:"at"`
	Items []persistedDropURL `json:"items"`
}

type persistedDropURL struct {
	URL        string    `json:"url"`
	Depth      int       `json:"depth"`
	RetryAt    time.Time `json:"retryAt,omitempty"`
	RetryCount int       `json:"retryCount,omitempty"`
	At         time.Time `json:"at,omitempty"`
}

func (b *droppedBatch) persistable() persistedDrop {
	out := persistedDrop{
		Host:  b.host,
		At:    b.at,
		Items: make([]persistedDropURL, 0, len(b.items)),
	}
	for _, entry := range b.items {
		out.Items = append(out.Items, persistedDropURL{
			URL:        entry.url,
			Depth:      entry.depth,
			RetryAt:    entry.retryAt,
			RetryCount: entry.retryCount,
		})
	}
	return out
}

// persistableURLDrops writes the recent single drops with their own
// timestamps. The bulk shape carries one time for the whole batch, so the
// per-entry time is only set here. Older records have no per-entry time and
// are restored with the batch time instead.
func (b *droppedBatch) persistableURLDrops() persistedDrop {
	out := persistedDrop{
		At:    b.at,
		Items: make([]persistedDropURL, 0, len(b.items)),
	}
	for _, entry := range b.items {
		at := entry.at
		if at.IsZero() {
			at = b.at
		}
		out.Items = append(out.Items, persistedDropURL{
			URL:        entry.url,
			Depth:      entry.depth,
			RetryAt:    entry.retryAt,
			RetryCount: entry.retryCount,
			At:         at,
		})
	}
	return out
}

func restoreDroppedBatch(saved persistedDrop) *droppedBatch {
	if len(saved.Items) == 0 {
		return nil
	}
	batch := &droppedBatch{
		host:  saved.Host,
		at:    saved.At,
		items: make([]droppedURL, 0, len(saved.Items)),
	}
	for _, entry := range saved.Items {
		at := entry.At
		if at.IsZero() {
			at = saved.At
		}
		batch.items = append(batch.items, droppedURL{
			url:        entry.URL,
			depth:      entry.Depth,
			retryAt:    entry.RetryAt,
			retryCount: entry.RetryCount,
			at:         at,
		})
	}
	return batch
}

// restoreURLDrops reads the single drop history in newest-first order. A
// record written before the history existed has just one item without a
// timestamp, which is still readable through restoreDroppedBatch.
func restoreURLDrops(saved persistedDrop) *droppedBatch {
	batch := restoreDroppedBatch(saved)
	if batch == nil {
		return nil
	}
	sort.SliceStable(batch.items, func(i, j int) bool {
		return batch.items[i].at.After(batch.items[j].at)
	})
	items := make([]droppedURL, 0, len(batch.items))
	seen := make(map[string]bool, len(batch.items))
	for _, entry := range batch.items {
		if seen[entry.url] {
			continue
		}
		seen[entry.url] = true
		items = append(items, entry)
	}
	if len(items) > maxURLDrops {
		items = items[:maxURLDrops]
	}
	batch.items = items
	if len(items) > 0 {
		batch.at = items[0].at
	}
	return batch
}

// prependURLDrop remembers a fresh single drop. A URL that was dropped and
// requeued earlier keeps only its newest record, so an undo never picks an
// outdated depth or retry window for it.
func prependURLDrop(batch *droppedBatch, entry droppedURL) *droppedBatch {
	if batch == nil {
		batch = &droppedBatch{}
	}
	items := make([]droppedURL, 0, len(batch.items)+1)
	items = append(items, entry)
	for _, old := range batch.items {
		if old.url == entry.url {
			continue
		}
		items = append(items, old)
	}
	if len(items) > maxURLDrops {
		items = items[:maxURLDrops]
	}
	batch.items = items
	batch.at = entry.at
	return batch
}

// removeURLDropAt forgets one entry without disturbing the rest of the
// history. The batch time follows the newest remaining entry.
func removeURLDropAt(batch *droppedBatch, idx int) *droppedBatch {
	if batch == nil || idx < 0 || idx >= len(batch.items) {
		return batch
	}
	items := make([]droppedURL, 0, len(batch.items)-1)
	items = append(items, batch.items[:idx]...)
	items = append(items, batch.items[idx+1:]...)
	if len(items) == 0 {
		return nil
	}
	batch.items = items
	batch.at = items[0].at
	return batch
}

type CrawlStatus struct {
	QueueSize   int32               `json:"queueSize"`
	Active      int32               `json:"active"`
	Crawling    bool                `json:"crawling"`
	Visited     int                 `json:"visited"`
	Documents   int                 `json:"documents"`
	Terms       int                 `json:"terms"`
	Paused      bool                `json:"paused"`
	HostStats   map[string]HostStat `json:"hostStats"`
	Retrying    int                 `json:"retrying"`
	RetryBudget int                 `json:"retryBudget"`
	RetryQueues map[string]int      `json:"retryQueues,omitempty"`
	Retries     []RetryStatus       `json:"retries,omitempty"`
	LastDrop    *DroppedBatch       `json:"lastDrop,omitempty"`
	LastURLDrop *DroppedURL         `json:"lastUrlDrop,omitempty"`
	URLDrops    []DroppedURL        `json:"urlDrops,omitempty"`
}

// New creates an engine. maxDepth < 0 means unlimited crawl depth; maxPages
// <= 0 means unlimited pages. The per-host page budget and per-page link cap
// come from the environment (PALSPIDER_MAX_PAGES_PER_HOST and
// PALSPIDER_MAX_LINKS_PER_PAGE).
func New(workerCount, maxDepth, maxPages int, st *store.Store) *Engine {
	ix := indexer.New()
	tr := trie.New()
	ls := indexer.NewLinkStore()

	e := &Engine{
		Indexer:      ix,
		Trie:         tr,
		Searcher:     searcher.New(ix, tr),
		LinkStore:    ls,
		Peers:        peer.New(),
		Store:        st,
		limiter:      crawler.NewRateLimiter(200 * time.Millisecond),
		workers:      workerCount,
		maxDepth:     maxDepth,
		maxPages:     maxPages,
		maxPerHost:   crawler.MaxPagesPerHost(),
		retryWindow:  retryWindowFromEnv(),
		retryBudget:  retryBudgetFromEnv(),
		urlChan:      make(chan crawlItem, 100000),
		priorityChan: make(chan crawlItem, priorityQueueSize),
		visited:      make(map[string]struct{}),
		fpSeen:       make(map[string]struct{}),
		pending:      make(map[string]int),
		retryCounts:  make(map[string]int),
		retryAt:      make(map[string]time.Time),
		hostRetries:  make(map[string]int),
		hostStats:    make(map[string]HostStat),
		hostDocs:     make(map[string]int),
		resumeCh:     make(chan struct{}),
	}
	// A closed channel means the crawler is running, so a worker can pass the
	// pause check without waiting.
	close(e.resumeCh)
	return e
}

func (e *Engine) Restore() error {
	if e.Store == nil {
		return nil
	}

	var docCount int

	err := e.Store.AllDocuments(func(id int, data []byte) error {
		var doc indexer.Document
		if err := json.Unmarshal(data, &doc); err != nil {
			return err
		}
		e.Indexer.RestoreDocument(doc)
		e.Trie.Insert(doc.URL, doc.ID)
		docCount++
		return nil
	})
	if err != nil {
		return err
	}

	err = e.Store.AllPostings(func(term string, data []byte) error {
		var postings map[int]int
		if err := json.Unmarshal(data, &postings); err != nil {
			return err
		}
		e.Indexer.RestorePostings(term, postings)
		return nil
	})
	if err != nil {
		return err
	}

	err = e.Store.AllLinkCounts(func(url string, count int) error {
		e.LinkStore.Set(url, count)
		return nil
	})
	if err != nil {
		return err
	}

	err = e.Store.AllVisited(func(url string) error {
		e.visited[url] = struct{}{}
		return nil
	})
	if err != nil {
		return err
	}

	err = e.Store.AllFingerprints(func(hash string) error {
		e.fpSeen[hash] = struct{}{}
		return nil
	})
	if err != nil {
		return err
	}

	// A bulk frontier drop survives a restart, so the undo action still
	// works after the process comes back up. The URLs themselves are already
	// in the visited set and are only put back on the frontier by the undo.
	saved, err := e.Store.LoadLastDrop()
	if err != nil {
		return err
	}
	if len(saved) > 0 {
		var batch persistedDrop
		if err := json.Unmarshal(saved, &batch); err != nil {
			return err
		}
		e.lastDrop = restoreDroppedBatch(batch)
		if e.lastDrop == nil {
			// An empty record has nothing to restore, so do not carry it
			// into the next restart.
			if err := e.Store.ClearLastDrop(); err != nil {
				return err
			}
		}
	}

	// Recent single URL drops are kept in their own slot, so undoing one does
	// not consume a bulk batch saved by a later host drop. The list also
	// survives a restart, including records written before the history was
	// added.
	savedURL, err := e.Store.LoadLastURLDrop()
	if err != nil {
		return err
	}
	if len(savedURL) > 0 {
		var batch persistedDrop
		if err := json.Unmarshal(savedURL, &batch); err != nil {
			return err
		}
		e.lastURLDrop = restoreURLDrops(batch)
		if e.lastURLDrop == nil {
			if err := e.Store.ClearLastURLDrop(); err != nil {
				return err
			}
		}
	}

	// Rebuild host counts from restored documents to ensure accuracy
	if e.maxPerHost > 0 {
		// Clear and rebuild
		for k := range e.hostDocs {
			delete(e.hostDocs, k)
		}
		err = e.Store.AllDocuments(func(id int, data []byte) error {
			var doc indexer.Document
			if err := json.Unmarshal(data, &doc); err != nil {
				return err
			}
			if h := hostOf(doc.URL); h != "" {
				e.hostDocs[h]++
			}
			return nil
		})
		if err != nil {
			return err
		}
	} else {
		if err := e.Store.AllHostCounts(func(host string, count int) error {
			e.hostDocs[host] = count
			return nil
		}); err != nil {
			return err
		}
	}

	nextID, err := e.Store.LoadNextDocID()
	if err != nil {
		return err
	}
	if nextID > 0 {
		e.Indexer.SetNextID(nextID)
	}

	log.Printf("Restored %d documents, %d visited, %d fingerprints from db",
		docCount, len(e.visited), len(e.fpSeen))
	return nil
}

// persistDoc writes the document, its postings, and any dirty link counts in
// one database transaction.
func (e *Engine) persistDoc(doc indexer.Document, terms []string, linkCounts map[string]int) {
	if e.Store == nil {
		return
	}
	postings := make(map[string]map[int]int, len(terms))
	seen := make(map[string]bool, len(terms))
	for _, term := range terms {
		if seen[term] {
			continue
		}
		seen[term] = true
		if p := e.Indexer.GetPostings(term); p != nil {
			postings[term] = p
		}
	}
	if err := e.Store.SaveDocumentBatch(doc.ID, doc, e.Indexer.NextID(), postings, linkCounts); err != nil {
		log.Printf("persist: %v", err)
	}
}

// markVisited records a URL as visited and its content fingerprint as seen,
// persisting both. It returns false when the URL was already known.
func (e *Engine) markVisited(normalized, fingerprint string) (urlKnown, fpKnown bool) {
	e.mu.Lock()
	if _, ok := e.visited[normalized]; ok {
		urlKnown = true
	} else {
		e.visited[normalized] = struct{}{}
	}
	if fingerprint != "" {
		if _, ok := e.fpSeen[fingerprint]; ok {
			fpKnown = true
		} else {
			e.fpSeen[fingerprint] = struct{}{}
		}
	}
	e.mu.Unlock()

	if e.Store != nil {
		if !urlKnown {
			e.Store.MarkVisited(normalized)
		}
		if fingerprint != "" && !fpKnown {
			e.Store.MarkFingerprint(fingerprint)
		}
	}
	return urlKnown, fpKnown
}

func (e *Engine) Seed(rawURL string) {
	normalized := crawler.NormalizeURL(rawURL)
	e.mu.Lock()
	if _, ok := e.visited[normalized]; ok {
		e.mu.Unlock()
		return
	}
	if _, ok := e.pending[normalized]; ok {
		e.mu.Unlock()
		return
	}
	e.visited[normalized] = struct{}{}
	e.pending[normalized] = 0
	e.mu.Unlock()

	if e.Store != nil {
		e.Store.MarkVisited(normalized)
	}

	if !e.enqueue(crawlItem{url: normalized, depth: 0}, 5*time.Second) {
		e.forgetVisited(normalized)
		e.mu.Lock()
		delete(e.pending, normalized)
		e.mu.Unlock()
	}
}

// forgetVisited removes a URL that could not be queued so a later seed can
// try again instead of treating it as already crawled.
func (e *Engine) forgetVisited(normalized string) {
	e.mu.Lock()
	delete(e.visited, normalized)
	e.mu.Unlock()
	if e.Store != nil {
		e.Store.DeleteVisited(normalized)
	}
}

// enqueue pushes an item onto the crawl queue, waiting up to wait when the
// queue is full (wait <= 0 means do not wait). It reports whether the item
// was accepted; callers must roll back bookkeeping on failure.
func (e *Engine) enqueue(item crawlItem, wait time.Duration) bool {
	if wait <= 0 {
		select {
		case e.urlChan <- item:
			return true
		default:
			log.Printf("queue full, dropping %s", item.url)
			return false
		}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case e.urlChan <- item:
		return true
	case <-timer.C:
		log.Printf("queue full, dropping %s", item.url)
		return false
	}
}

// AddDocument indexes a page directly (seed data or hand-picked content). The
// URL is normalized, marked visited, and fingerprinted so the crawler will not
// fetch and index the same page again.
func (e *Engine) AddDocument(rawURL, title, text string) {
	normalized := crawler.NormalizeURL(rawURL)
	fp := crawler.ContentFingerprint(text)
	urlKnown, _ := e.markVisited(normalized, fp)
	if urlKnown {
		return
	}

	terms := crawler.Tokenize(text)
	id := e.Indexer.AddDocument(normalized, title, text, terms)
	e.Trie.Insert(normalized, id)
	e.countHostDoc(normalized)

	linkCount := e.LinkStore.Get(normalized)
	e.Indexer.SetLinkCount(id, linkCount)

	e.persistDoc(indexer.Document{
		ID: id, URL: normalized, Title: title, Text: text, LinkCount: linkCount,
	}, terms, nil)
}

func (e *Engine) Start(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	e.cancel = cancel

	for range e.workers {
		e.wg.Add(1)
		go e.worker(ctx)
	}

	go e.monitorQueue(ctx)
}

func (e *Engine) Stop() {
	if e.cancel != nil {
		e.cancel()
	}
	e.wg.Wait()
}

func (e *Engine) Search(query string, limit int) []searcher.Result {
	return e.SearchWithSort(query, limit, "")
}

func (e *Engine) SearchWithSort(query string, limit int, rawSort string) []searcher.Result {
	localResults := e.Searcher.SearchWithSort(query, limit, rawSort)

	if e.Peers == nil || len(e.Peers.List()) == 0 {
		return localResults
	}

	ch := make(chan []searcher.Result, 1)
	go func() {
		peerResults := e.Peers.SearchAll(query, limit, peerSearchTimeout)
		var remote []searcher.Result
		for _, pr := range peerResults {
			if pr.Error == nil {
				remote = append(remote, pr.Results...)
			}
		}
		ch <- remote
	}()

	var remoteResults []searcher.Result
	select {
	case remoteResults = <-ch:
	case <-time.After(peerSearchBudget):
	}

	return mergeResultsWithSort(localResults, remoteResults, limit, rawSort)
}

func (e *Engine) SearchLocal(query string, limit int) []searcher.Result {
	return e.Searcher.Search(query, limit)
}

func (e *Engine) SearchLocalWithSort(query string, limit int, rawSort string) []searcher.Result {
	return e.Searcher.SearchWithSort(query, limit, rawSort)
}

func (e *Engine) Related(rawURL string, limit int) []searcher.Result {
	return e.Searcher.Related(rawURL, limit)
}

// ExportResult is one document in a JSON export. It mirrors the indexed
// document without the internal bookkeeping fields.
type ExportResult struct {
	ID        int    `json:"id"`
	URL       string `json:"url"`
	Title     string `json:"title"`
	Text      string `json:"text"`
	LinkCount int    `json:"linkCount"`
}

// ExportTotal returns the number of indexed documents available for export.
func (e *Engine) ExportTotal() int {
	return e.Indexer.LiveDocCount()
}

// ExportEach streams indexed documents in ascending ID order to fn, applying
// offset and limit (limit <= 0 means no cap). The returned value is the total
// number of indexed documents so callers can report pagination metadata.
//
// Documents are handed to fn one at a time instead of being collected into a
// slice, so a streaming format such as NDJSON can be written without
// materializing the whole page in memory.
func (e *Engine) ExportEach(offset, limit int, fn func(ExportResult) error) (int, error) {
	docs := e.Indexer.AllDocs()
	total := len(docs)
	if offset < 0 {
		offset = 0
	}
	if offset >= total {
		return total, nil
	}
	docs = docs[offset:]
	if limit > 0 && limit < len(docs) {
		docs = docs[:limit]
	}
	for _, doc := range docs {
		if err := fn(ExportResult{
			ID:        doc.ID,
			URL:       doc.URL,
			Title:     doc.Title,
			Text:      doc.Text,
			LinkCount: doc.LinkCount,
		}); err != nil {
			return total, err
		}
	}
	return total, nil
}

// ExportDocuments returns indexed documents in ascending ID order, applying
// offset and limit (limit <= 0 means no cap). The second return value is the
// total number of indexed documents so callers can report pagination metadata.
func (e *Engine) ExportDocuments(offset, limit int) ([]ExportResult, int) {
	var out []ExportResult
	total, _ := e.ExportEach(offset, limit, func(doc ExportResult) error {
		out = append(out, doc)
		return nil
	})
	return out, total
}

// SitemapEach streams the URLs of indexed documents in ascending ID order to
// fn, so a sitemap can be written without materializing an extra copy of the
// corpus. When host is non-empty only URLs whose hostname equals it or is a
// subdomain of it are emitted. limit caps the number of URLs written
// (limit <= 0 means no cap), but every matching document is still visited so
// the returned total reflects all eligible URLs rather than just the page.
func (e *Engine) SitemapEach(host string, limit int, fn func(rawURL string) error) (int, error) {
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), ".")
	total := 0
	written := 0
	for _, doc := range e.Indexer.AllDocs() {
		if !hostMatchesURL(doc.URL, host) {
			continue
		}
		total++
		if limit > 0 && written >= limit {
			continue
		}
		if err := fn(doc.URL); err != nil {
			return total, err
		}
		written++
	}
	return total, nil
}

// hostMatchesURL reports whether rawURL belongs to host, matching the host
// itself or any subdomain. An empty host matches every URL.
func hostMatchesURL(rawURL, host string) bool {
	if host == "" {
		return true
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	got := strings.Trim(strings.ToLower(parsed.Hostname()), ".")
	return got == host || strings.HasSuffix(got, "."+host)
}

func mergeResults(local, remote []searcher.Result, limit int) []searcher.Result {
	return mergeResultsWithSort(local, remote, limit, string(searcher.SortRelevance))
}

func mergeResultsWithSort(local, remote []searcher.Result, limit int, rawSort string) []searcher.Result {
	if limit <= 0 {
		return nil
	}
	seen := make(map[string]bool, len(local)+len(remote))
	results := make([]searcher.Result, 0, len(local)+len(remote))

	for _, r := range local {
		if !seen[r.URL] {
			seen[r.URL] = true
			results = append(results, r)
		}
	}
	for _, r := range remote {
		if !seen[r.URL] {
			seen[r.URL] = true
			results = append(results, r)
		}
	}

	mode := searcher.NormalizeSortOrder(rawSort)
	sort.Slice(results, func(i, j int) bool {
		switch mode {
		case searcher.SortNewest:
			if results[i].ID != results[j].ID {
				return results[i].ID > results[j].ID
			}
		case searcher.SortOldest:
			if results[i].ID != results[j].ID {
				return results[i].ID < results[j].ID
			}
		case searcher.SortMostLinked:
			if results[i].LinkCount != results[j].LinkCount {
				return results[i].LinkCount > results[j].LinkCount
			}
		default:
			if results[i].Score != results[j].Score {
				return results[i].Score > results[j].Score
			}
		}
		if results[i].Score != results[j].Score {
			return results[i].Score > results[j].Score
		}
		if results[i].LinkCount != results[j].LinkCount {
			return results[i].LinkCount > results[j].LinkCount
		}
		return results[i].ID < results[j].ID
	})

	if limit < len(results) {
		results = results[:limit]
	}
	return results
}

func (e *Engine) Suggest(prefix string, limit int) []string {
	return e.Searcher.Suggest(prefix, limit)
}

// ClearQueue drops everything that is waiting and forgets the URLs it
// dropped, so a later seed or link can pick them up again. Retries that are
// parked on their window are dropped as well, otherwise the queue fills up
// again on its own once those windows open.
func (e *Engine) ClearQueue() {
	e.mu.Lock()
	// The generation tells a parked retry that the queue was cleared while
	// it was waiting, so it does not put its URL back.
	e.queueGen++
	for url := range e.pending {
		delete(e.pending, url)
	}
	for url := range e.retryAt {
		delete(e.retryAt, url)
	}
	for url := range e.retryCounts {
		delete(e.retryCounts, url)
	}
	for host := range e.hostRetries {
		delete(e.hostRetries, host)
	}
	// A cleared queue has nothing left to restore, so older drops must not
	// come back through an undo action, even after a restart.
	e.lastDrop = nil
	e.saveLastDropLocked()
	e.lastURLDrop = nil
	e.saveLastURLDropLocked()
	e.mu.Unlock()

	var dropped []string
	drain := func(ch chan crawlItem) {
		for {
			select {
			case item := <-ch:
				// A dropped URL is not visited any more, so it can be crawled
				// again later.
				e.mu.Lock()
				delete(e.visited, item.url)
				e.mu.Unlock()
				dropped = append(dropped, item.url)
			default:
				return
			}
		}
	}
	drain(e.urlChan)
	drain(e.priorityChan)
	if e.Store != nil && len(dropped) > 0 {
		if err := e.Store.DeleteVisitedBatch(dropped); err != nil {
			log.Printf("clear queue: %v", err)
		}
	}
	atomic.StoreInt32(&e.queueSize, 0)
}

// DropURL removes one URL from the crawl frontier and marks it visited, so
// the same link is not queued again until Requeue resets it. A copy that is
// already sitting in a worker channel is ignored when it is dequeued because
// the URL is no longer pending. The drop is remembered with the other recent
// single drops, so it can be selected for undo with its depth and any
// remaining retry window.
func (e *Engine) DropURL(rawURL string) bool {
	normalized := crawler.NormalizeURL(rawURL)
	e.mu.Lock()
	depth, pending := e.pending[normalized]
	if !pending {
		e.mu.Unlock()
		return false
	}
	entry := droppedURL{url: normalized, depth: depth, retryCount: e.retryCounts[normalized], at: time.Now()}
	if at, retrying := e.retryAt[normalized]; retrying {
		entry.retryAt = at
		delete(e.retryAt, normalized)
		e.releaseHostRetryLocked(normalized)
	}
	delete(e.pending, normalized)
	delete(e.retryCounts, normalized)
	e.visited[normalized] = struct{}{}
	e.lastURLDrop = prependURLDrop(e.lastURLDrop, entry)
	e.saveLastURLDropLocked()
	e.mu.Unlock()

	if e.Store != nil {
		e.Store.MarkVisited(normalized)
	}
	return true
}

// PrioritizeURL puts a queued URL at the front of the crawl order. Retrying
// URLs are refused because their window is part of the host's politeness
// budget; requeue them instead when the wait should be skipped. The ordinary
// copy stays on the main queue and is discarded when it is dequeued, since
// the first copy to claim the URL removes it from pending.
func (e *Engine) PrioritizeURL(rawURL string) bool {
	normalized := crawler.NormalizeURL(rawURL)
	e.mu.Lock()
	depth, pending := e.pending[normalized]
	if !pending {
		e.mu.Unlock()
		return false
	}
	if _, retrying := e.retryAt[normalized]; retrying {
		e.mu.Unlock()
		return false
	}
	select {
	case e.priorityChan <- crawlItem{url: normalized, depth: depth}:
		e.mu.Unlock()
		return true
	default:
		e.mu.Unlock()
		return false
	}
}

// DropHost removes every frontier entry for host and its subdomains and marks
// those URLs visited, so links to them are not queued again until Requeue
// resets them. Retrying URLs are dropped as well, and their per-host retry
// slots are released. The dropped set is remembered so UndoDropHost can put it
// back. It returns how many entries were dropped.
func (e *Engine) DropHost(host string) int {
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return 0
	}

	e.mu.Lock()
	var dropped []string
	var items []droppedURL
	for rawURL, depth := range e.pending {
		if !hostMatchesURL(rawURL, host) {
			continue
		}
		entry := droppedURL{url: rawURL, depth: depth, retryCount: e.retryCounts[rawURL]}
		if at, retrying := e.retryAt[rawURL]; retrying {
			entry.retryAt = at
		}
		items = append(items, entry)
		dropped = append(dropped, rawURL)
		delete(e.pending, rawURL)
		delete(e.retryCounts, rawURL)
		if _, retrying := e.retryAt[rawURL]; retrying {
			delete(e.retryAt, rawURL)
			e.releaseHostRetryLocked(rawURL)
		}
		e.visited[rawURL] = struct{}{}
	}
	if len(items) > 0 {
		e.lastDrop = &droppedBatch{host: host, at: time.Now(), items: items}
		e.saveLastDropLocked()
	}
	e.mu.Unlock()

	if e.Store != nil && len(dropped) > 0 {
		if err := e.Store.MarkVisitedBatch(dropped); err != nil {
			log.Printf("drop host: %v", err)
		}
	}
	return len(dropped)
}

// UndoDropHost restores the URLs removed by the most recent non-empty bulk
// frontier drop. URLs that were waiting on a retry keep the remaining part of
// their window and attempt count, while the rest go back on the queue. A batch
// can be undone once; the next call returns an empty host and zero URLs.
func (e *Engine) UndoDropHost() (string, int) {
	e.mu.Lock()
	batch := e.lastDrop
	if batch == nil {
		e.mu.Unlock()
		return "", 0
	}
	e.lastDrop = nil

	// Clear the persisted visited marks before the URLs become pending again.
	// A worker that claims a restored URL writes the mark back afterwards, so
	// the database never ends up with an in-memory visited URL that the store
	// forgot. The persisted batch is cleared after the visited marks, so an
	// interrupted undo can still be retried after a restart.
	if e.Store != nil {
		urls := make([]string, 0, len(batch.items))
		for _, entry := range batch.items {
			urls = append(urls, entry.url)
		}
		if err := e.Store.DeleteVisitedBatch(urls); err != nil {
			log.Printf("undo drop: %v", err)
		}
	}
	e.saveLastDropLocked()
	e.mu.Unlock()

	now := time.Now()
	items := make([]crawlItem, 0, len(batch.items))
	e.mu.Lock()
	for _, entry := range batch.items {
		if _, pending := e.pending[entry.url]; pending {
			// Something queued the URL again in the meantime, so leave that
			// copy alone instead of adding a duplicate.
			continue
		}
		e.pending[entry.url] = entry.depth
		delete(e.visited, entry.url)
		if entry.retryCount > 0 {
			e.retryCounts[entry.url] = entry.retryCount
		}
		if !entry.retryAt.IsZero() && entry.retryAt.After(now) {
			e.retryAt[entry.url] = entry.retryAt
			if host := hostOf(entry.url); host != "" {
				e.hostRetries[host]++
			}
		}
		items = append(items, crawlItem{url: entry.url, depth: entry.depth})
	}
	e.mu.Unlock()

	queued := 0
	for _, item := range items {
		if e.enqueue(item, 0) {
			queued++
			continue
		}
		// The queue was full, so roll the entry back and let a later link
		// discovery pick the URL up again.
		e.mu.Lock()
		delete(e.pending, item.url)
		delete(e.retryCounts, item.url)
		if _, retrying := e.retryAt[item.url]; retrying {
			delete(e.retryAt, item.url)
			e.releaseHostRetryLocked(item.url)
		}
		e.mu.Unlock()
	}
	return batch.host, queued
}

// UndoDropURL restores the URL removed by the most recent single frontier
// drop. Older drops are left alone; use UndoDropURLByURL to select one. A URL
// that was waiting on a retry keeps the remaining part of its window and its
// attempt count. A URL that is already back in the frontier is left alone and
// reported as not restored.
func (e *Engine) UndoDropURL() (string, bool) {
	rawURL, restored, _ := e.undoURLDrop("", false)
	return rawURL, restored
}

// UndoDropURLByURL restores a specific URL from the recent single drop
// history. It returns the normalized URL, whether the URL was put back on the
// frontier, and whether the URL was in the history at all. The third result
// separates an unknown URL from one that was already queued again.
func (e *Engine) UndoDropURLByURL(rawURL string) (string, bool, bool) {
	return e.undoURLDrop(rawURL, true)
}

func (e *Engine) undoURLDrop(rawURL string, byURL bool) (string, bool, bool) {
	// The plain undo has no URL to report when the history is empty. Only a
	// selected undo echoes the URL back to its caller.
	normalized := ""
	if byURL {
		normalized = crawler.NormalizeURL(rawURL)
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	batch := e.lastURLDrop
	if batch == nil || len(batch.items) == 0 {
		return normalized, false, false
	}
	idx := 0
	if byURL {
		found := false
		for i, item := range batch.items {
			if item.url == normalized {
				idx = i
				found = true
				break
			}
		}
		if !found {
			return normalized, false, false
		}
	}
	entry := batch.items[idx]
	if _, pending := e.pending[entry.url]; pending {
		e.lastURLDrop = removeURLDropAt(batch, idx)
		e.saveLastURLDropLocked()
		return entry.url, false, true
	}

	// Clear the persisted visited mark before the URL becomes pending again.
	// A worker that claims the restored URL writes the mark back afterwards.
	if e.Store != nil {
		if err := e.Store.DeleteVisited(entry.url); err != nil {
			log.Printf("undo URL drop: %v", err)
		}
	}
	e.pending[entry.url] = entry.depth
	delete(e.visited, entry.url)
	if entry.retryCount > 0 {
		e.retryCounts[entry.url] = entry.retryCount
	}
	if !entry.retryAt.IsZero() && entry.retryAt.After(time.Now()) {
		e.retryAt[entry.url] = entry.retryAt
		if host := hostOf(entry.url); host != "" {
			e.hostRetries[host]++
		}
	}

	// The send is nonblocking, so the history stays protected by the same
	// lock that guards the frontier. If the queue is full, keep both the
	// drop record and the visited mark so the operator can retry the undo
	// instead of losing the URL entirely.
	if !e.enqueue(crawlItem{url: entry.url, depth: entry.depth}, 0) {
		delete(e.pending, entry.url)
		delete(e.retryCounts, entry.url)
		if _, retrying := e.retryAt[entry.url]; retrying {
			delete(e.retryAt, entry.url)
			e.releaseHostRetryLocked(entry.url)
		}
		e.visited[entry.url] = struct{}{}
		if e.Store != nil {
			if err := e.Store.MarkVisited(entry.url); err != nil {
				log.Printf("undo URL drop rollback: %v", err)
			}
		}
		return entry.url, false, true
	}
	e.lastURLDrop = removeURLDropAt(batch, idx)
	e.saveLastURLDropLocked()
	return entry.url, true, true
}

// DiscardLastURLDrop forgets the newest single URL drop without touching the
// frontier. Older drops remain available for a selected undo. The dropped URL
// stays visited and out of the queue. It reports whether there was a drop to
// discard.
func (e *Engine) DiscardLastURLDrop() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lastURLDrop == nil || len(e.lastURLDrop.items) == 0 {
		return false
	}
	e.lastURLDrop = removeURLDropAt(e.lastURLDrop, 0)
	e.saveLastURLDropLocked()
	return true
}

// DiscardURLDropByURL forgets one selected URL from the recent single drop
// history without touching the frontier. The URL is normalized the same way
// the crawler normalizes seeds and discovered links. Other drops remain
// available for undo or discard. It returns the normalized URL and whether the
// history held a drop for it.
func (e *Engine) DiscardURLDropByURL(rawURL string) (string, bool) {
	normalized := crawler.NormalizeURL(rawURL)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lastURLDrop == nil {
		return normalized, false
	}
	idx := -1
	for i, item := range e.lastURLDrop.items {
		if item.url == normalized {
			idx = i
			break
		}
	}
	if idx < 0 {
		return normalized, false
	}
	e.lastURLDrop = removeURLDropAt(e.lastURLDrop, idx)
	e.saveLastURLDropLocked()
	return normalized, true
}

// DiscardAllURLDrops forgets every record in the recent single URL drop
// history without touching the frontier. The dropped URLs stay visited and
// skipped, so only the chance to undo them is lost. It returns how many drops
// were discarded.
func (e *Engine) DiscardAllURLDrops() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lastURLDrop == nil || len(e.lastURLDrop.items) == 0 {
		return 0
	}
	discarded := len(e.lastURLDrop.items)
	e.lastURLDrop = nil
	e.saveLastURLDropLocked()
	return discarded
}

// UndoAllURLDrops restores every URL in the recent single drop history. URLs
// that were already back in the frontier are removed from the history and do
// not count as restored. If the queue is full, the affected entries are kept
// in the history so the operator can retry. It returns how many URLs were
// restored and how many records were in the history.
func (e *Engine) UndoAllURLDrops() (int, int) {
	e.mu.Lock()
	defer e.mu.Unlock()

	batch := e.lastURLDrop
	if batch == nil || len(batch.items) == 0 {
		return 0, 0
	}

	remaining := make([]droppedURL, 0, len(batch.items))
	restored := 0
	total := len(batch.items)
	now := time.Now()
	for _, entry := range batch.items {
		if _, pending := e.pending[entry.url]; pending {
			continue
		}

		if e.Store != nil {
			if err := e.Store.DeleteVisited(entry.url); err != nil {
				log.Printf("undo URL drop: %v", err)
			}
		}
		e.pending[entry.url] = entry.depth
		delete(e.visited, entry.url)
		if entry.retryCount > 0 {
			e.retryCounts[entry.url] = entry.retryCount
		}
		if !entry.retryAt.IsZero() && entry.retryAt.After(now) {
			e.retryAt[entry.url] = entry.retryAt
			if host := hostOf(entry.url); host != "" {
				e.hostRetries[host]++
			}
		}

		if !e.enqueue(crawlItem{url: entry.url, depth: entry.depth}, 0) {
			delete(e.pending, entry.url)
			delete(e.retryCounts, entry.url)
			if _, retrying := e.retryAt[entry.url]; retrying {
				delete(e.retryAt, entry.url)
				e.releaseHostRetryLocked(entry.url)
			}
			e.visited[entry.url] = struct{}{}
			if e.Store != nil {
				if err := e.Store.MarkVisited(entry.url); err != nil {
					log.Printf("undo URL drop rollback: %v", err)
				}
			}
			remaining = append(remaining, entry)
			continue
		}
		restored++
	}

	if len(remaining) == 0 {
		e.lastURLDrop = nil
	} else {
		e.lastURLDrop = &droppedBatch{at: batch.at, items: remaining}
	}
	e.saveLastURLDropLocked()
	return restored, total
}

// LastURLDropInfo describes the newest single drop that UndoDropURL would
// restore, or nil when there is nothing to undo.
func (e *Engine) LastURLDropInfo() *DroppedURL {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastURLDropInfoLocked()
}

// URLDropsInfo lists the recent single drops in the order they were made,
// newest first. Operators use it to pick one URL to restore.
func (e *Engine) URLDropsInfo() []DroppedURL {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.urlDropsInfoLocked()
}

// saveLastURLDropLocked writes the current single drop history, or removes it
// when there is nothing left to restore. The caller must hold e.mu.
func (e *Engine) saveLastURLDropLocked() {
	if e.Store == nil {
		return
	}
	var err error
	if e.lastURLDrop == nil {
		err = e.Store.ClearLastURLDrop()
	} else {
		err = e.Store.SaveLastURLDrop(e.lastURLDrop.persistableURLDrops())
	}
	if err != nil {
		log.Printf("persist last URL drop: %v", err)
	}
}

func (e *Engine) urlDropsInfoLocked() []DroppedURL {
	if e.lastURLDrop == nil || len(e.lastURLDrop.items) == 0 {
		return nil
	}
	out := make([]DroppedURL, 0, len(e.lastURLDrop.items))
	for _, item := range e.lastURLDrop.items {
		at := item.at
		if at.IsZero() {
			at = e.lastURLDrop.at
		}
		out = append(out, DroppedURL{
			URL: item.url,
			At:  at.Format(time.RFC3339),
		})
	}
	return out
}

func (e *Engine) lastURLDropInfoLocked() *DroppedURL {
	drops := e.urlDropsInfoLocked()
	if len(drops) == 0 {
		return nil
	}
	return &drops[0]
}

// DiscardLastDrop forgets the remembered bulk drop without touching the
// frontier. The dropped URLs stay visited and out of the queue, so only the
// chance to undo the drop is lost. It reports whether there was a batch to
// discard.
func (e *Engine) DiscardLastDrop() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lastDrop == nil {
		return false
	}
	e.lastDrop = nil
	e.saveLastDropLocked()
	return true
}

// LastDropInfo describes the bulk drop that UndoDropHost would restore, or nil
// when there is nothing to undo.
func (e *Engine) LastDropInfo() *DroppedBatch {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastDropInfoLocked()
}

// saveLastDropLocked writes the current undo batch, or removes it when there
// is nothing left to restore. The caller must hold e.mu so concurrent bulk
// drops cannot persist their batches out of order.
func (e *Engine) saveLastDropLocked() {
	if e.Store == nil {
		return
	}
	var err error
	if e.lastDrop == nil {
		err = e.Store.ClearLastDrop()
	} else {
		err = e.Store.SaveLastDrop(e.lastDrop.persistable())
	}
	if err != nil {
		log.Printf("persist last drop: %v", err)
	}
}

func (e *Engine) lastDropInfoLocked() *DroppedBatch {
	if e.lastDrop == nil {
		return nil
	}
	return &DroppedBatch{
		Host: e.lastDrop.host,
		URLs: len(e.lastDrop.items),
		At:   e.lastDrop.at.Format(time.RFC3339),
	}
}

// PrioritizeHost puts every queued URL for host and its subdomains at the
// front of the crawl order. URLs waiting on a retry window are left alone
// because that wait is part of the host's politeness budget; use Requeue when
// the wait should be skipped. It returns how many URLs were prioritized, which
// may be lower than the host backlog when the priority queue is full.
func (e *Engine) PrioritizeHost(host string) int {
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return 0
	}

	prioritized := 0
	e.mu.Lock()
	for rawURL, depth := range e.pending {
		if !hostMatchesURL(rawURL, host) {
			continue
		}
		if _, retrying := e.retryAt[rawURL]; retrying {
			continue
		}
		select {
		case e.priorityChan <- crawlItem{url: rawURL, depth: depth}:
			prioritized++
		default:
			e.mu.Unlock()
			return prioritized
		}
	}
	e.mu.Unlock()
	return prioritized
}

func (e *Engine) Requeue(rawURL string) bool {
	normalized := crawler.NormalizeURL(rawURL)
	e.mu.Lock()
	if _, retrying := e.retryAt[normalized]; retrying {
		delete(e.retryAt, normalized)
		e.releaseHostRetryLocked(normalized)
	}
	delete(e.retryCounts, normalized)
	delete(e.pending, normalized)
	delete(e.visited, normalized)
	e.pending[normalized] = 0
	e.mu.Unlock()

	if e.Store != nil {
		e.Store.DeleteVisited(normalized)
	}
	if !e.enqueue(crawlItem{url: normalized, depth: 0}, 5*time.Second) {
		e.mu.Lock()
		delete(e.pending, normalized)
		e.mu.Unlock()
		return false
	}
	return true
}

// Pause stops the workers before they take another URL. A URL that a worker
// already holds waits for the resume instead of going back on the queue, so
// its place, including a priority action, is kept.
func (e *Engine) Pause() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.paused {
		return
	}
	e.paused = true
	e.resumeCh = make(chan struct{})
}

func (e *Engine) Resume() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.paused {
		return
	}
	e.paused = false
	close(e.resumeCh)
}

func (e *Engine) Paused() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.paused
}

// waitWhilePaused blocks until the crawler is running again. It returns false
// when the context ends first, which lets a stopping worker leave without
// touching the frontier.
func (e *Engine) waitWhilePaused(ctx context.Context) bool {
	for {
		e.mu.Lock()
		if !e.paused {
			e.mu.Unlock()
			return true
		}
		resume := e.resumeCh
		e.mu.Unlock()

		select {
		case <-ctx.Done():
			return false
		case <-resume:
		}
	}
}

func (e *Engine) HostStats() map[string]HostStat {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]HostStat, len(e.hostStats))
	for k, v := range e.hostStats {
		out[k] = v
	}
	return out
}

// countHostDoc records that a page from rawURL's host was added to the index,
// which is what the per-host page budget counts against.
func (e *Engine) countHostDoc(rawURL string) {
	if e.maxPerHost <= 0 {
		return
	}
	host := hostOf(rawURL)
	if host == "" {
		return
	}
	var count int
	e.mu.Lock()
	e.hostDocs[host]++
	count = e.hostDocs[host]
	e.mu.Unlock()
	if e.Store != nil {
		if err := e.Store.SaveHostCount(host, count); err != nil {
			log.Printf("persist host count: %v", err)
		}
	}
}

// hostHasBudget reports whether host still has room under the per-host page
// budget. It counts indexed pages only, so a host just over its budget stops
// queueing new links until pages are indexed or the budget is raised. Zero
// means unlimited.
func (e *Engine) hostHasBudget(host string) bool {
	if e.maxPerHost <= 0 {
		return true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.hostDocs[host] < e.maxPerHost
}

// hostOf returns the hostname of rawURL, or an empty string when it does not
// parse.
func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func (e *Engine) recordHostStats(rawURL string, ok bool, err error) {
	host := hostOf(rawURL)
	if host == "" {
		return
	}
	e.mu.Lock()
	stat := e.hostStats[host]
	stat.Requests++
	if ok {
		stat.Successes++
	} else {
		stat.Failures++
		if err != nil {
			stat.LastError = err.Error()
		}
	}
	stat.LastSeen = time.Now().Format(time.RFC3339)
	e.hostStats[host] = stat
	e.mu.Unlock()
}

func (e *Engine) Stats() Stats {
	e.mu.Lock()
	visited := len(e.visited)
	paused := e.paused
	hosts := make(map[string]HostStat, len(e.hostStats))
	for k, v := range e.hostStats {
		hosts[k] = v
	}
	e.mu.Unlock()
	return Stats{
		Documents: e.Indexer.DocCount(),
		Terms:     e.Indexer.TermCount(),
		Visited:   visited,
		QueueSize: atomic.LoadInt32(&e.queueSize),
		Active:    atomic.LoadInt32(&e.active),
		Paused:    paused,
		HostStats: hosts,
	}
}

func (e *Engine) CrawlStatus() CrawlStatus {
	e.mu.Lock()
	visited := len(e.visited)
	paused := e.paused
	hosts := make(map[string]HostStat, len(e.hostStats))
	for k, v := range e.hostStats {
		hosts[k] = v
	}
	retryQueues := make(map[string]int, len(e.hostRetries))
	for h, c := range e.hostRetries {
		retryQueues[h] = c
	}
	retries := make([]RetryStatus, 0, len(e.retryAt))
	for u, at := range e.retryAt {
		in := int64(time.Until(at).Seconds())
		if in < 0 {
			in = 0
		}
		retries = append(retries, RetryStatus{
			URL:     u,
			Host:    hostOf(u),
			RetryAt: at.Format(time.RFC3339),
			In:      in,
		})
	}
	retrying := len(e.retryAt)
	retryBudget := e.retryBudget
	lastDrop := e.lastDropInfoLocked()
	lastURLDrop := e.lastURLDropInfoLocked()
	urlDrops := e.urlDropsInfoLocked()
	e.mu.Unlock()
	queueSize := atomic.LoadInt32(&e.queueSize)
	active := atomic.LoadInt32(&e.active)
	return CrawlStatus{
		QueueSize:   queueSize,
		Active:      active,
		Crawling:    active > 0 || queueSize > 0,
		Visited:     visited,
		Documents:   e.Indexer.DocCount(),
		Terms:       e.Indexer.TermCount(),
		Paused:      paused,
		HostStats:   hosts,
		Retrying:    retrying,
		RetryBudget: retryBudget,
		RetryQueues: retryQueues,
		Retries:     retries,
		LastDrop:    lastDrop,
		LastURLDrop: lastURLDrop,
		URLDrops:    urlDrops,
	}
}

// QueueSnapshot returns the URLs waiting in the frontier, including those
// parked on a retry window. host limits the result to one host and its
// subdomains. offset and limit page through the sorted items; limit <= 0
// returns every matching item. Hosts and totals describe all matching items,
// not just the returned page.
func (e *Engine) QueueSnapshot(host string, offset, limit int) QueueSnapshot {
	return e.QueueSnapshotWithDropHost(host, "", offset, limit)
}

// QueueSnapshotWithDropHost is QueueSnapshot with a filter on the recent single
// URL drop history. urlDropHost restricts URLDrops to one host and its
// subdomains; an empty value keeps every record. URLDropsTotal always reports
// the size of the full history, even when the filter hides some records, so a
// caller can tell a filtered list from an empty one. LastURLDrop still names
// the newest drop overall, because the plain undo action always restores that
// record. The whole filtered drop history is returned.
func (e *Engine) QueueSnapshotWithDropHost(host, urlDropHost string, offset, limit int) QueueSnapshot {
	return e.QueueSnapshotWithDropPage(host, urlDropHost, offset, limit, 0, 0)
}

// QueueSnapshotWithDropPage pages the recent single URL drop history separately
// from the frontier. dropOffset skips matching drops and dropLimit caps the
// page; a dropLimit <= 0 returns the whole filtered history. URLDropsTotal stays
// the size of the full history, while URLDropsFilteredTotal counts the records
// left after urlDropHost is applied.
func (e *Engine) QueueSnapshotWithDropPage(host, urlDropHost string, offset, limit, dropOffset, dropLimit int) QueueSnapshot {
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), ".")
	urlDropHost = strings.Trim(strings.ToLower(strings.TrimSpace(urlDropHost)), ".")
	if offset < 0 {
		offset = 0
	}
	if dropOffset < 0 {
		dropOffset = 0
	}

	e.mu.Lock()
	items := make([]QueueItem, 0, len(e.pending))
	hosts := make(map[string]QueueHost)
	queued, retrying := 0, 0
	for rawURL, depth := range e.pending {
		if !hostMatchesURL(rawURL, host) {
			continue
		}
		item := QueueItem{
			URL:    rawURL,
			Host:   hostOf(rawURL),
			Depth:  depth,
			Status: "queued",
		}
		entry := hosts[item.Host]
		if at, ok := e.retryAt[rawURL]; ok {
			item.Status = "retrying"
			item.RetryAt = at.Format(time.RFC3339)
			item.In = int64(time.Until(at).Seconds())
			if item.In < 0 {
				item.In = 0
			}
			entry.Retrying++
			retrying++
		} else {
			entry.Queued++
			queued++
		}
		hosts[item.Host] = entry
		items = append(items, item)
	}
	lastDrop := e.lastDropInfoLocked()
	lastURLDrop := e.lastURLDropInfoLocked()
	urlDrops := e.urlDropsInfoLocked()
	e.mu.Unlock()

	urlDropsTotal := len(urlDrops)
	if urlDropHost != "" {
		urlDrops = filterURLDropsByHost(urlDrops, urlDropHost)
	}
	urlDropsFilteredTotal := len(urlDrops)
	if dropOffset > urlDropsFilteredTotal {
		dropOffset = urlDropsFilteredTotal
	}
	urlDrops = urlDrops[dropOffset:]
	if dropLimit > 0 && len(urlDrops) > dropLimit {
		urlDrops = urlDrops[:dropLimit]
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].Host != items[j].Host {
			return items[i].Host < items[j].Host
		}
		return items[i].URL < items[j].URL
	})
	total := len(items)
	if offset > total {
		offset = total
	}
	items = items[offset:]
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	return QueueSnapshot{
		QueueSize:             len(e.urlChan) + len(e.priorityChan),
		Total:                 total,
		Queued:                queued,
		Retrying:              retrying,
		Offset:                offset,
		Limit:                 limit,
		Hosts:                 hosts,
		LastDrop:              lastDrop,
		LastURLDrop:           lastURLDrop,
		URLDrops:              urlDrops,
		URLDropsTotal:         urlDropsTotal,
		URLDropsFilteredTotal: urlDropsFilteredTotal,
		URLDropsOffset:        dropOffset,
		URLDropsLimit:         dropLimit,
		Items:                 items,
	}
}

// filterURLDropsByHost keeps the drops whose URL belongs to host or one of its
// subdomains. The history order is preserved.
func filterURLDropsByHost(drops []DroppedURL, host string) []DroppedURL {
	if host == "" {
		return drops
	}
	out := make([]DroppedURL, 0, len(drops))
	for _, drop := range drops {
		if hostMatchesURL(drop.URL, host) {
			out = append(out, drop)
		}
	}
	return out
}

func (e *Engine) monitorQueue(ctx context.Context) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			atomic.StoreInt32(&e.queueSize, int32(len(e.urlChan)+len(e.priorityChan)))
		}
	}
}

func (e *Engine) worker(ctx context.Context) {
	defer e.wg.Done()

	for {
		if !e.waitWhilePaused(ctx) {
			return
		}
		// A URL an operator asked to prioritize is taken before the ordinary
		// queue whenever a worker is free, so the frontier action has an
		// effect straight away.
		select {
		case <-ctx.Done():
			return
		case item := <-e.priorityChan:
			e.handleItem(ctx, item)
			continue
		default:
		}

		select {
		case <-ctx.Done():
			return
		case item := <-e.priorityChan:
			e.handleItem(ctx, item)
		case item := <-e.urlChan:
			e.handleItem(ctx, item)
		}
	}
}

func (e *Engine) handleItem(ctx context.Context, item crawlItem) {
	// The pause may have started after the worker took the item. Hold it
	// until the crawler runs again rather than putting it back, so a
	// priority action is not lost.
	if !e.waitWhilePaused(ctx) {
		return
	}
	if delay := e.retryDelay(item.url); delay > 0 {
		e.parkRetry(ctx, item, delay)
		return
	}
	if !e.takeQueued(item) {
		return
	}
	e.processURL(ctx, item)
}

// takeQueued claims the frontier entry for item and moves it from pending to
// visited. It returns false for a stale copy, such as one that is still in a
// channel after the URL was dropped or already fetched from a prioritized
// copy, so the worker does not process the same URL twice.
func (e *Engine) takeQueued(item crawlItem) bool {
	e.mu.Lock()
	if _, pending := e.pending[item.url]; !pending {
		e.mu.Unlock()
		return false
	}
	delete(e.pending, item.url)
	if _, retrying := e.retryAt[item.url]; retrying {
		delete(e.retryAt, item.url)
		e.releaseHostRetryLocked(item.url)
	}
	_, known := e.visited[item.url]
	if !known {
		e.visited[item.url] = struct{}{}
	}
	e.mu.Unlock()

	if !known && e.Store != nil {
		e.Store.MarkVisited(item.url)
	}
	return true
}

// releaseHostRetryLocked frees one retry slot for the host of rawURL.
// Callers must hold e.mu. A slot is held only while that URL waits on its
// retry, so dequeuing an unrelated page from the same host must not free it.
func (e *Engine) releaseHostRetryLocked(rawURL string) {
	host := hostOf(rawURL)
	if host == "" {
		return
	}
	if e.hostRetries[host] > 0 {
		e.hostRetries[host]--
		if e.hostRetries[host] == 0 {
			delete(e.hostRetries, host)
		}
	}
}

// parkRetry holds a URL until its retry window opens and then puts it back
// on the queue. The wait ends early when the engine stops, and a queue that
// is cleared in the meantime drops the URL instead of restoring it.
func (e *Engine) parkRetry(ctx context.Context, item crawlItem, delay time.Duration) {
	e.mu.Lock()
	gen := e.queueGen
	e.mu.Unlock()

	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		// The URL goes back on the queue while the lock is held, so a queue
		// clear either happens before this check or after the push, never
		// in between.
		e.mu.Lock()
		_, stillRetrying := e.retryAt[item.url]
		if e.queueGen != gen || !stillRetrying || !e.enqueue(item, 0) {
			delete(e.pending, item.url)
			delete(e.retryAt, item.url)
			delete(e.retryCounts, item.url)
			e.releaseHostRetryLocked(item.url)
		}
		e.mu.Unlock()
	}()
}

func (e *Engine) retryDelay(rawURL string) time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	at, ok := e.retryAt[rawURL]
	if !ok {
		return 0
	}
	delay := time.Until(at)
	if delay < 0 {
		return 0
	}
	return delay
}

// retryBackoff returns how long to wait before the next attempt of a URL
// that already failed a number of times. The wait grows with every attempt
// and carries a random jitter, so a group of workers that failed on the
// same host does not hit it again all at once.
func (e *Engine) retryBackoff(attempt int) time.Duration {
	var base time.Duration
	switch {
	case attempt <= 1:
		base = e.retryWindow
	case attempt == 2:
		base = 2 * e.retryWindow
	default:
		base = 4 * e.retryWindow
	}
	if base <= 0 {
		return 0
	}
	// The wait drifts by up to a tenth of the window in either direction, so
	// the backoff keeps its shape while the exact moment moves.
	spread := int64(base * retryJitterPercent / 100)
	if spread < 1 {
		spread = 1
	}
	return base + time.Duration(rand.Int64N(2*spread+1)-spread)
}

// scheduleRetry puts a URL that failed with a transient error back on the
// queue so it is fetched again once the retry window opens. Permanent
// failures, such as a refused host, an excluded path, or a page that is not
// there, are dropped instead, and a URL that keeps failing is given up on
// once the retry budget is spent.
func (e *Engine) scheduleRetry(rawURL string, depth int, err error) {
	if err == nil || crawler.IsPermanent(err) {
		// A permanent failure is not retried, so drop any retry bookkeeping
		// the URL still carries instead of leaving it in the retry status.
		e.mu.Lock()
		if _, retrying := e.retryAt[rawURL]; retrying {
			delete(e.retryAt, rawURL)
			e.releaseHostRetryLocked(rawURL)
		}
		delete(e.retryCounts, rawURL)
		delete(e.pending, rawURL)
		e.mu.Unlock()
		return
	}

	host := hostOf(rawURL)
	e.mu.Lock()
	_, alreadyRetrying := e.retryAt[rawURL]
	if e.retryBudget > 0 && host != "" && !alreadyRetrying {
		if e.hostRetries[host] >= e.retryBudget {
			// One unreachable site cannot keep the frontier busy.
			delete(e.retryAt, rawURL)
			delete(e.retryCounts, rawURL)
			delete(e.pending, rawURL)
			e.visited[rawURL] = struct{}{}
			e.mu.Unlock()
			if e.Store != nil {
				e.Store.MarkVisited(rawURL)
			}
			return
		}
	}
	attempt := e.retryCounts[rawURL] + 1
	e.retryCounts[rawURL] = attempt
	if attempt > maxRetries {
		// The retry budget is spent, so the URL counts as visited and is
		// not picked up again.
		if _, retrying := e.retryAt[rawURL]; retrying {
			delete(e.retryAt, rawURL)
			e.releaseHostRetryLocked(rawURL)
		}
		delete(e.retryCounts, rawURL)
		delete(e.pending, rawURL)
		e.visited[rawURL] = struct{}{}
		e.mu.Unlock()
		if e.Store != nil {
			e.Store.MarkVisited(rawURL)
		}
		return
	}
	e.retryAt[rawURL] = time.Now().Add(e.retryBackoff(attempt))
	delete(e.visited, rawURL)
	// The URL is marked pending so another page that links to it does not
	// queue a second copy while the retry is waiting.
	e.pending[rawURL] = depth
	if host != "" && !alreadyRetrying {
		e.hostRetries[host]++
	}
	e.mu.Unlock()

	if e.Store != nil {
		e.Store.DeleteVisited(rawURL)
	}

	if !e.enqueue(crawlItem{url: rawURL, depth: depth}, 0) {
		e.mu.Lock()
		delete(e.pending, rawURL)
		delete(e.retryAt, rawURL)
		delete(e.retryCounts, rawURL)
		e.releaseHostRetryLocked(rawURL)
		e.mu.Unlock()
	}
}

// markDequeued moves a URL from pending to visited so the "discovered" stat
// reflects everything the crawler has picked up. When the URL was waiting on
// a retry, the attempt consumes its per-host retry slot. The retry count is
// kept so a URL that keeps failing runs out of attempts instead of being
// retried forever.
func (e *Engine) markDequeued(item crawlItem) {
	e.mu.Lock()
	delete(e.pending, item.url)
	if _, retrying := e.retryAt[item.url]; retrying {
		delete(e.retryAt, item.url)
		e.releaseHostRetryLocked(item.url)
	}
	_, known := e.visited[item.url]
	if !known {
		e.visited[item.url] = struct{}{}
	}
	e.mu.Unlock()

	if !known && e.Store != nil {
		e.Store.MarkVisited(item.url)
	}
}

func (e *Engine) processURL(ctx context.Context, item crawlItem) {
	rawURL := item.url
	atomic.AddInt32(&e.active, 1)
	defer atomic.AddInt32(&e.active, -1)

	html, err := crawler.FetchContext(ctx, rawURL, e.limiter)
	if err != nil {
		e.recordHostStats(rawURL, false, err)
		if ctx.Err() == nil {
			log.Printf("crawl: %s: %v", rawURL, err)
			e.scheduleRetry(rawURL, item.depth, err)
		}
		return
	}
	e.recordHostStats(rawURL, true, nil)
	e.mu.Lock()
	// The retry slot, if any, was released when the worker dequeued this
	// URL, so only the attempt counter needs clearing here.
	delete(e.retryCounts, rawURL)
	delete(e.retryAt, rawURL)
	e.mu.Unlock()

	title, text := crawler.ExtractText(html)
	if text != "" {
		fp := crawler.ContentFingerprint(text)
		_, fpKnown := e.markVisited(rawURL, fp)
		if fpKnown {
			return
		}
		if _, exists := e.Indexer.IDForURL(rawURL); exists {
			return
		}
	}

	// Links are discovered even when the page has no indexable text so link
	// farms, SPAs, and noscript-only pages still lead the crawler onward.
	dirtyLinks, toEnqueue := e.discover(rawURL, html, item.depth)

	if text == "" {
		if e.Store != nil {
			if err := e.Store.SaveLinkCounts(dirtyLinks); err != nil {
				log.Printf("persist links: %v", err)
			}
		}
		e.enqueueAll(ctx, toEnqueue)
		return
	}

	terms := crawler.Tokenize(text)
	docID := e.Indexer.AddDocument(rawURL, title, text, terms)
	e.Trie.Insert(rawURL, docID)
	e.countHostDoc(rawURL)

	linkCount := e.LinkStore.Get(rawURL)
	e.Indexer.SetLinkCount(docID, linkCount)

	e.persistDoc(indexer.Document{
		ID: docID, URL: rawURL, Title: title, Text: text, LinkCount: linkCount,
	}, terms, dirtyLinks)

	e.enqueueAll(ctx, toEnqueue)
}

// discover extracts links from html, bumps in-degree counts, and returns the
// dirty counts plus the crawl targets that are within the depth and page
// limits and not already visited or pending.
func (e *Engine) discover(rawURL, html string, depth int) (map[string]int, []crawlItem) {
	base, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil
	}
	links := crawler.LimitLinks(crawler.ExtractLinks(html, base))
	dirtyLinks := make(map[string]int, len(links))
	var toEnqueue []crawlItem
	for _, link := range links {
		e.LinkStore.Increment(link)
		dirtyLinks[link] = e.LinkStore.Get(link)

		normalized := crawler.NormalizeURL(link)
		if err := crawler.CheckCrawlExclusions(normalized); err != nil {
			// The link is still counted above so in-degree stays accurate,
			// but noisy routes and query traps never reach the queue.
			continue
		}
		childDepth := depth + 1
		if e.maxDepth >= 0 && childDepth > e.maxDepth {
			continue
		}
		if e.maxPages > 0 && e.Indexer.DocCount() >= e.maxPages {
			continue
		}
		// Per-host budgets keep one noisy site from filling the index. Links
		// that fall outside the budget are still counted for in-degree.
		if !e.hostHasBudget(hostOf(normalized)) {
			continue
		}

		e.mu.Lock()
		if _, visited := e.visited[normalized]; visited {
			e.mu.Unlock()
			continue
		}
		if _, pending := e.pending[normalized]; pending {
			e.mu.Unlock()
			continue
		}
		e.pending[normalized] = childDepth
		e.mu.Unlock()

		toEnqueue = append(toEnqueue, crawlItem{url: normalized, depth: childDepth})
	}
	return dirtyLinks, toEnqueue
}

// enqueueAll queues discovered URLs without ever blocking indefinitely: when
// the queue is full the pending mark is rolled back so another parent page
// (or a later re-crawl) can rediscover the URL.
func (e *Engine) enqueueAll(ctx context.Context, items []crawlItem) {
	for _, child := range items {
		if ctx.Err() != nil {
			return
		}
		if !e.enqueue(child, 0) {
			e.mu.Lock()
			delete(e.pending, child.url)
			e.mu.Unlock()
		}
	}
}
