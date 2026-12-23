package nacos

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dobyte/due/v2/config"
	coreconfig "github.com/dobyte/due/v2/core/config"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	"github.com/nacos-group/nacos-sdk-go/v2/clients"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/cache"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/config_client"
	"github.com/nacos-group/nacos-sdk-go/v2/common/constant"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/util"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
	"golang.org/x/sync/errgroup"
)

// Name is the name of the config source.
const Name = "nacos"

const (
	// loadConcurrency limits the concurrent content fetches of one config list page, so that a full
	// load does not allocate an unbounded number of requests and goroutines at once.
	loadConcurrency = 8
	// searchPageSize is the page size used when paging through the config list of a group.
	searchPageSize = 20
	// refreshInterval is the interval at which the config list of a group is searched again to
	// detect added or removed configuration items.
	refreshInterval = 10 * time.Second
)

// cachedItem is the cached content of one config item.
type cachedItem struct {
	md5     string // Md5 reported by the config list
	content string // Config content
}

// Source is a config source backed by Nacos.
type Source struct {
	err          error              // Error encountered while building the client
	opts         *options           // Config options
	ctx          context.Context    // Context
	cancel       context.CancelFunc // Cancel function
	builtin      bool               // Whether the client is built in
	opsMu        sync.RWMutex       // Guards the client against the in-flight Load and Store calls
	closeErr     error
	wake         chan struct{}
	rescan       chan struct{}
	dirtyMu      sync.Mutex
	dirty        map[string]struct{}
	refreshState refreshState          // Owned exclusively by refresh.
	baseline     map[string]string     // Last full load for direct Watch calls, guarded by cacheMu.
	listening    map[string]struct{}   // dataIds whose listener is registered; refresh goroutine only
	searchFailed bool                  // Whether a search failure was logged; refresh goroutine only
	patternMode  bool                  // Whether the file list contains "*" patterns
	watchSeq     atomic.Uint64         // monotonically increasing watcher registration generation
	watchers     sync.Map              // Watcher set
	once         sync.Once             // Ensures the shutdown runs only once
	closed       atomic.Bool           // Whether the source has been closed
	wg           sync.WaitGroup        // Wait group for goroutine exit
	cacheMu      sync.Mutex            // Guards the content cache
	cache        map[string]cachedItem // Content cache of the last full load, keyed by dataId
}

// NewSource creates a config source. It builds a Nacos config center client from
// the options and starts the refresh worker for readable sources. When an
// external client is supplied it takes precedence, and the caller is responsible
// for closing it.
func NewSource(opts ...Option) config.Source {
	o := defaultOptions()
	for _, opt := range opts {
		opt(o)
	}

	// The SDK substitutes DEFAULT_GROUP for empty groups on point reads.
	// Use the same key for failover checks, list requests and listeners.
	o.groupName = configGroup(o.groupName)
	o.files = coreconfig.NormalizeFiles(o.files)

	for _, file := range coreconfig.UnmatchableFiles(o.files) {
		log.Warnf("config file entry %q is absolute or contains a directory traversal, it will never be matched", file)
	}

	s := &Source{opts: o}
	for _, file := range o.files {
		if coreconfig.IsWildcard(file) {
			s.patternMode = true
			break
		}
	}

	s.ctx, s.cancel = context.WithCancel(o.ctx)
	s.listening = make(map[string]struct{})
	s.wake = make(chan struct{}, 1)
	s.rescan = make(chan struct{}, 1)
	s.dirty = make(map[string]struct{})
	s.refreshState = newRefreshState(len(s.fixedItems()) > 0)
	s.cache = make(map[string]cachedItem)

	if o.client == nil {
		o.client, s.err = s.buildClient()
		s.builtin = true
	}

	if s.err == nil && o.mode != config.WriteOnly {
		s.wg.Go(s.refresh)
	}

	return s
}

// Name returns the name of the config source.
func (s *Source) Name() string {
	return Name
}

// WriteOnly lets the configurator skip startup reads and watch retries.
func (s *Source) WriteOnly() bool { return s.opts.mode == config.WriteOnly }

// ReconcilesOnWatch tells the configurator to leave recovery to the refresh
// worker. The worker reconciles each new watcher against its startup snapshot.
func (s *Source) ReconcilesOnWatch() bool { return true }

// Load loads configuration items.
//
// When the first entry of file is not empty it loads only that item, which must be among the
// configured files when a fixed file list is set; otherwise it loads the fixed file list when one
// is configured, or pages through and loads every item under the group. Further entries are
// ignored. On the very first full load (cache empty) Load asks the client to export all contents
// in one shot if supported, so N GetConfig calls are replaced by a single ZIP download. Later full
// loads keep the md5-reuse shortcut.
//
// A configured file entry may contain the "*" wildcard. In that case Load searches the group,
// narrowed by the server-side blur pattern of each entry, keeps only the matching items and never
// uses the export shortcut, so that the content of unmatched configurations is not loaded into
// memory.
func (s *Source) Load(ctx context.Context, file ...string) ([]*config.Configuration, error) {
	if s.err != nil {
		return nil, s.err
	}

	s.opsMu.RLock()
	defer s.opsMu.RUnlock()

	if s.closed.Load() {
		return nil, errors.ErrClosedConfigSource
	}

	if s.opts.mode == config.WriteOnly {
		return nil, errors.ErrNoOperationPermission
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(file) > 0 && file[0] != "" {
		if err := coreconfig.ValidateFileEntry(file[0]); err != nil {
			return nil, err
		}

		// A configured file list also constrains an explicit load, so that this source only exposes
		// the configurations it is configured to load and listen to.
		if len(s.opts.files) > 0 && !s.matchFile(file[0]) {
			return nil, errors.ErrFileNotConfigured
		}

		configuration, err := s.load(ctx, file[0])
		if err != nil {
			return nil, err
		}

		return []*config.Configuration{configuration}, nil
	}

	var (
		items    []model.ConfigItem
		exported map[string]string
		err      error
		fixed    = len(s.opts.files) > 0 && !s.patternMode
	)
	if fixed {
		items = s.fixedItems()
	} else {
		if len(s.opts.files) == 0 && !s.opts.openKMS && s.cacheIsEmpty() {
			if ec, ok := s.opts.client.(exportClient); ok {
				exported, _ = ec.Export(s.opts.groupName)
			}
		}
		items, err = s.discover(ctx)
		if err != nil {
			return nil, err
		}
		for i, item := range items {
			if content, ok := exported[item.DataId]; ok && matchesDigest(content, item.Md5) {
				items[i].Content = content
			}
		}
	}
	configs, entries, err := s.loadItems(ctx, items)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sort.Slice(configs, func(i, j int) bool { return configs[i].FullPath < configs[j].FullPath })
	baseline := snapshotDigests(configs, entries)
	s.cacheMu.Lock()
	if !fixed {
		s.cache = entries
	}
	// A direct Load followed by Watch still starts from the last full load.
	s.baseline = baseline
	s.cacheMu.Unlock()
	return configs, nil
}

// load loads a single configuration item. It fetches the content from the Nacos
// server by dataId and converts it into the unified configuration structure.
func (s *Source) load(ctx context.Context, file string) (*config.Configuration, error) {
	content, err := s.fetchContent(ctx, file)
	if err != nil {
		return nil, err
	}

	return s.conv(file, content), nil
}

// matchFile reports whether dataId is selected by the configured file list, which may mix exact
// dataIds and "*" patterns.
func (s *Source) matchFile(dataId string) bool {
	return coreconfig.MatchFile(s.opts.files, dataId)
}

// fixedItems converts an exact file list into config list items, so that loading reuses the same
// per-item logic as a full group load. The items carry no md5, so the content of every listed
// dataId is fetched and the export shortcut is skipped. Wildcard entries are handled separately.
func (s *Source) fixedItems() []model.ConfigItem {
	items := make([]model.ConfigItem, 0, len(s.opts.files))
	for _, file := range s.opts.files {
		if coreconfig.IsWildcard(file) {
			continue
		}
		items = append(items, model.ConfigItem{DataId: file})
	}

	return items
}

// discover returns the config list items selected by the configured files. A group with no file
// list yields every item. With a pattern list the candidate set is narrowed by one server-side blur
// pattern per entry and then filtered by the configured files; exact entries are appended when the
// search does not return them. The result is deduplicated and sorted by dataId.
func (s *Source) discover(ctx context.Context) ([]model.ConfigItem, error) {
	var (
		terms = s.searchTerms()
		full  = len(terms) == 0
		items = make([]model.ConfigItem, 0)
		seen  = make(map[string]struct{})
	)

	collect := func(pageItems []model.ConfigItem) {
		for i := range pageItems {
			item := pageItems[i]
			if _, ok := seen[item.DataId]; ok {
				continue
			}
			if len(s.opts.files) > 0 && !s.matchFile(item.DataId) {
				continue
			}

			seen[item.DataId] = struct{}{}
			items = append(items, item)
		}
	}

	// The whole group is scanned when no pattern is configured; otherwise every pattern narrows the
	// server-side search, which keeps the candidate set small.
	if full {
		if err := s.eachSearchPage(ctx, "", collect); err != nil {
			return nil, err
		}
	} else {
		for _, term := range terms {
			if err := s.eachSearchPage(ctx, term, collect); err != nil {
				return nil, err
			}
		}
	}

	// An exact entry is not covered by a pattern search, so add the missing ones. The synthetic item
	// carries no md5 and its content is fetched individually.
	for _, file := range s.opts.files {
		if coreconfig.IsWildcard(file) {
			continue
		}
		if _, ok := seen[file]; ok {
			continue
		}

		seen[file] = struct{}{}
		items = append(items, model.ConfigItem{DataId: file})
	}

	sort.Slice(items, func(i, j int) bool {
		return items[i].DataId < items[j].DataId
	})

	return items, nil
}

// searchTerms returns the deduplicated wildcard entries of the configured files. Nacos matches the
// dataId of a blur search as a pattern in which "*" is the wildcard, so the entry itself is sent to
// the server instead of a literal keyword. It returns nil when no pattern is configured, in which
// case the caller scans the whole group once.
func (s *Source) searchTerms() []string {
	var (
		seen  = make(map[string]struct{}, len(s.opts.files))
		terms = make([]string, 0, len(s.opts.files))
	)

	for _, file := range s.opts.files {
		if !coreconfig.IsWildcard(file) {
			continue
		}

		if _, ok := seen[file]; ok {
			continue
		}

		seen[file] = struct{}{}
		terms = append(terms, file)
	}

	if len(terms) == 0 {
		return nil
	}

	return terms
}

func configGroup(group string) string {
	if group == "" {
		return defaultGroupName
	}
	return group
}

// Nacos v1 may return the public namespace as an empty tenant, while
// the v3 API uses the explicit namespace ID.
func configNamespace(tenant string) string {
	if tenant == "" {
		return "public"
	}
	return tenant
}

// eachSearchPage pages through the config list of the group and calls fn for every page. dataId is
// used as the server-side blur pattern; an empty value lists the whole group.
func (s *Source) eachSearchPage(ctx context.Context, dataId string, fn func([]model.ConfigItem)) error {
	var (
		total int
		pages int
		seen  = make(map[string]struct{})
	)
	for index := 1; ; index++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := s.searchPage(index, dataId)
		if err != nil {
			return err
		}
		if page == nil || page.PageItems == nil {
			return errors.New("missing config page")
		}
		if index == 1 {
			total, pages = page.TotalCount, page.PagesAvailable
			if total == 0 && len(page.PageItems) == 0 && (pages == 0 || pages == 1) && page.PageNumber == 1 {
				return nil
			}
		}
		if page.PageNumber != index || page.TotalCount != total || page.PagesAvailable != pages ||
			pages < index || len(page.PageItems) == 0 || total < pages {
			return fmt.Errorf("inconsistent Nacos config page %d", index)
		}
		for _, item := range page.PageItems {
			// Reject the entire scan. Filtering an out-of-scope item could
			// make a partial catalog look like a confirmed deletion.
			if configGroup(item.Group) != configGroup(s.opts.groupName) ||
				configNamespace(item.Tenant) != configNamespace(s.opts.namespaceId) {
				return fmt.Errorf("unexpected group %q or namespace %q on Nacos config page %d", item.Group, item.Tenant, index)
			}
			if _, exists := seen[item.DataId]; exists || item.DataId == "" {
				return fmt.Errorf("invalid or duplicate dataId on config page %d", index)
			}
			seen[item.DataId] = struct{}{}
		}
		if len(seen) > total || (len(seen) == total && index < pages) {
			return errors.New("inconsistent Nacos config count")
		}
		fn(page.PageItems)
		if index == pages {
			if len(seen) != total {
				return fmt.Errorf("incomplete config list: got %d of %d", len(seen), total)
			}
			return nil
		}
	}
}

func matchesDigest(content, digest string) bool {
	return digest != "" && strings.EqualFold(util.Md5(content), digest)
}

// loadItems loads the selected items. It reuses the cached content of an unchanged item and
// fetches the content of a new or changed one, with a bounded number of concurrent requests. The
// first failure cancels the remaining fetches.
func (s *Source) loadItems(ctx context.Context, items []model.ConfigItem) ([]*config.Configuration, map[string]cachedItem, error) {
	var (
		mu      sync.Mutex
		configs = make([]*config.Configuration, 0, len(items))
		entries = make(map[string]cachedItem, len(items))
	)

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(loadConcurrency)

	for _, item := range items {
		g.Go(func() error {
			content, ok := s.cachedContent(item)
			if !ok {
				fetched, err := s.fetchContent(gctx, item.DataId)
				if err != nil {
					return err
				}

				if !s.opts.openKMS && item.Md5 != "" && !matchesDigest(fetched, item.Md5) {
					return fmt.Errorf("Nacos content changed while loading %q", item.DataId)
				}
				content = fetched
			}

			mu.Lock()
			configs = append(configs, s.conv(item.DataId, content))
			if !s.opts.openKMS && item.Md5 != "" {
				// An entry without md5 can never be reused, so it is not recorded.
				entries[item.DataId] = cachedItem{md5: item.Md5, content: content}
			}
			mu.Unlock()

			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, nil, err
	}

	return configs, entries, nil
}

// cachedContent returns the content of an item that does not need to be fetched again. The content
// of an unchanged item is reused from the previous load, and a page that carries the content itself
// is used as is.
func (s *Source) cachedContent(item model.ConfigItem) (string, bool) {
	if s.opts.openKMS {
		// Decryption has to run on the content returned by the server.
		return "", false
	}

	if item.Content != "" && (item.Md5 == "" || matchesDigest(item.Content, item.Md5)) {
		return item.Content, true
	}

	if item.Md5 == "" {
		return "", false
	}

	s.cacheMu.Lock()
	entry, ok := s.cache[item.DataId]
	s.cacheMu.Unlock()

	if ok && entry.md5 == item.Md5 && entry.content != "" {
		return entry.content, true
	}

	return "", false
}

// fetchContent fetches the content of one dataId from the Nacos server.
func (s *Source) fetchContent(ctx context.Context, file string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	// DisableUseSnapShot does not cover SDK failover overrides, which are
	// consulted before the network. Reject those explicitly in strict mode.
	if s.builtin && !s.opts.allowSnapshot {
		key := util.GetConfigCacheKey(file, s.opts.groupName, s.opts.namespaceId)
		name := cache.GetConfigFailOverContentFileName(key, filepath.Join(s.opts.cacheDir, "config"))
		if info, err := os.Stat(name); err == nil {
			if info.Size() > 0 {
				return "", fmt.Errorf("local Nacos failover override for %q in strict mode", file)
			}
		} else if !os.IsNotExist(err) {
			return "", err
		}
	}
	return s.opts.client.GetConfig(vo.ConfigParam{
		DataId: file,
		Group:  s.opts.groupName,
	})
}

// invalidateCache drops the cached content of an item whose content changed.
func (s *Source) invalidateCache(file string) {
	s.cacheMu.Lock()
	delete(s.cache, file)
	s.cacheMu.Unlock()
}

// cacheIsEmpty reports whether the content cache has no entry. It is used to decide whether the
// export shortcut can substitute N GetConfig calls during the very first full load.
func (s *Source) cacheIsEmpty() bool {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	return len(s.cache) == 0
}

// exportClient is implemented by config clients that can batch-export all configurations at once,
// bypassing N individual GetConfig requests on the first full load. listClient implements it; the
// fallback SDK client does not, so Load degrades to per-config fetch transparently.
type exportClient interface {
	Export(group string) (map[string]string, error)
}

// Store stores a configuration item.
//
// It supports only the write-only and read-write modes. After a successful
// publish the server pushes the change to every registered watcher. When a file
// list is configured, only a file selected by it can be stored.
func (s *Source) Store(ctx context.Context, file string, content []byte) error {
	if s.err != nil {
		return s.err
	}

	s.opsMu.RLock()
	defer s.opsMu.RUnlock()

	if s.closed.Load() {
		return errors.ErrClosedConfigSource
	}

	if s.opts.mode != config.WriteOnly && s.opts.mode != config.ReadWrite {
		return errors.ErrNoOperationPermission
	}

	if err := coreconfig.ValidateFileEntry(file); err != nil {
		return err
	}

	// A configured file list also constrains an explicit store, so that this source only writes the
	// configurations it is configured to manage.
	if len(s.opts.files) > 0 && !s.matchFile(file) {
		return errors.ErrFileNotConfigured
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	data := string(content)

	ok, err := s.opts.client.PublishConfig(vo.ConfigParam{
		DataId:  file,
		Group:   s.opts.groupName,
		Content: data,
		Type:    s.parseFileType(file),
	})
	if err != nil {
		return err
	}

	if !ok {
		return errors.ErrConfigStoreFailed
	}

	s.onChange(s.opts.namespaceId, s.opts.groupName, file, data)

	return nil
}

type watchProgressKey struct{ source *Source }

// WithWatchSnapshot binds a configurator's startup snapshot to its watch
// context. Reuse the context for successive watches of the same consumer.
// Only digests are retained. A failed startup passes an empty snapshot.
func (s *Source) WithWatchSnapshot(ctx context.Context, initial []*config.Configuration) context.Context {
	progress := &watchProgress{digests: snapshotDigests(initial, nil)}
	return context.WithValue(ctx, watchProgressKey{s}, progress)
}

// Watch reconciles against the last successful full Load unless the context
// carries this consumer's own progress from WithWatchSnapshot.
func (s *Source) Watch(ctx context.Context) (config.Watcher, error) {
	if s.err != nil {
		return nil, s.err
	}

	if s.opts.mode == config.WriteOnly {
		return nil, errors.ErrNoOperationPermission
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w := newWatcher(ctx, s)
	// Snapshot the baseline before admitting results from background reads.
	w.generation = s.watchSeq.Add(1)
	s.watchers.Store(w, struct{}{})

	// The source may have been closed between the context check above and the registration, in
	// which case the shutdown no longer visits the watcher. Stop it so that Next does not block
	// forever on a closed source.
	if s.closed.Load() || (s.ctx != nil && s.ctx.Err() != nil) {
		_ = w.Stop()

		return nil, errors.ErrClosedConfigSource
	}

	select {
	case s.rescan <- struct{}{}:
	default:
	}
	return w, nil
}

// Close closes the config source. It cancels the context, terminates the refresh worker, stops the registered watchers and closes the built-in client;
// Close performs the shutdown only once.
func (s *Source) Close() error {
	if s.err != nil {
		s.cancel()
		return s.err
	}

	// Ensure the shutdown runs only once to avoid closing the client twice and panicking.
	s.once.Do(func() {
		s.closed.Store(true)
		s.cancel()

		// Stop consumers before waiting for SDK operations that cannot be canceled.
		s.stopWatchers()
		s.wg.Wait()

		// Wait for the in-flight Load and Store calls before the client is closed, so that the client
		// is never destroyed under a running request.
		s.opsMu.Lock()
		if s.builtin {
			s.opts.client.CloseClient()
		}
		s.opsMu.Unlock()
	})

	return s.closeErr
}

func (s *Source) stopWatchers() {
	s.watchers.Range(func(key, _ any) bool {
		_ = key.(*watcher).Stop()
		return true
	})
}

// searchPage requests one page of the config list of the group. Loading and the periodic search
// share it so that both page through the same view with the same page size. dataId narrows the
// search with the server-side blur keyword; an empty value lists the whole group.
func (s *Source) searchPage(pageNo int, dataId string) (*model.ConfigPage, error) {
	return s.opts.client.SearchConfig(vo.SearchConfigParam{
		Search:   "blur",
		DataId:   dataId,
		Group:    s.opts.groupName,
		PageNo:   pageNo,
		PageSize: searchPageSize,
	})
}

// buildClient builds the Nacos config client. It parses the server address list
// and builds a Nacos config center client; an address may carry an optional
// scheme, defaulting to http.
//
// The built-in client lists configurations through the Nacos v3 admin API when
// the server supports it, so a periodic search does not transfer the content of
// every configuration. Servers without the v3 admin API fall back to the SDK
// search at runtime.
func (s *Source) buildClient() (config_client.IConfigClient, error) {
	serverConfigs, _, err := newServerConfigs(s.opts.urls)

	if len(serverConfigs) == 0 {
		if err != nil {
			return nil, err
		}

		return nil, errors.New("invalid server urls")
	}

	if s.opts.cacheDir == "" {
		s.opts.cacheDir = defaultCacheDir
	}
	clientConfig := newClientConfig(s.opts)
	client, err := clients.NewConfigClient(vo.NacosClientParam{
		ServerConfigs: serverConfigs,
		ClientConfig:  &clientConfig,
	})
	if err != nil {
		return nil, err
	}

	return newListConfigClient(client, s.opts), nil
}

// newServerConfigs parses the server address list. An address may carry an optional scheme,
// defaulting to http. An invalid address is logged and skipped so that the remaining addresses
// stay usable; the returned endpoint and error describe the first invalid address, if any.
func newServerConfigs(urls []string) ([]constant.ServerConfig, string, error) {
	configs := make([]constant.ServerConfig, 0, len(urls))

	var (
		firstErr    error
		firstBadURL string
	)

	for _, v := range urls {
		serverConfig, err := parseServerConfig(v)
		if err != nil {
			log.Warnf("%s parse failed: %v", v, err)
			if firstErr == nil {
				firstErr, firstBadURL = err, v
			}
			continue
		}

		configs = append(configs, serverConfig)
	}

	return configs, firstBadURL, firstErr
}

// parseServerConfig parses one server address, prepending http when no scheme is present.
func parseServerConfig(addr string) (constant.ServerConfig, error) {
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}

	raw, err := url.Parse(addr)
	if err != nil {
		return constant.ServerConfig{}, err
	}

	host, p, err := net.SplitHostPort(raw.Host)
	if err != nil {
		return constant.ServerConfig{}, err
	}

	port, err := strconv.ParseUint(p, 10, 64)
	if err != nil {
		return constant.ServerConfig{}, err
	}

	return constant.ServerConfig{
		Scheme:      raw.Scheme,
		ContextPath: raw.Path,
		IpAddr:      host,
		Port:        port,
	}, nil
}

// newClientConfig builds the Nacos client config from the source options.
func newClientConfig(o *options) constant.ClientConfig {
	return constant.ClientConfig{
		TimeoutMs:            uint64(o.timeout.Milliseconds()),
		NamespaceId:          o.namespaceId,
		ClusterName:          o.clusterName,
		Endpoint:             o.endpoint,
		RegionId:             o.regionId,
		AccessKey:            o.accessKey,
		SecretKey:            o.secretKey,
		OpenKMS:              o.openKMS,
		CacheDir:             o.cacheDir,
		Username:             o.username,
		Password:             o.password,
		LogDir:               o.logDir,
		LogLevel:             o.logLevel,
		NotLoadCacheAtStart:  true,
		DisableUseSnapShot:   !o.allowSnapshot,
		UpdateCacheWhenEmpty: true,
	}
}

// parseFileType converts the configuration type. It maps the file extension of
// the dataId to a Nacos config type supporting only json, xml and yaml; any other
// format falls back to the default text type.
func (s *Source) parseFileType(file string) string {
	switch strings.ToLower(strings.TrimPrefix(path.Ext(file), ".")) {
	case "json":
		return "json"
	case "xml":
		return "xml"
	case "yml", "yaml":
		return "yaml"
	default:
		return "text"
	}
}

// conv converts a configuration. It converts a dataId and its content into the
// unified configuration structure, using the file extension of the dataId as the
// config format. The dataId is relative to the group, so it is the path within the
// source, while the file and name are derived from its base name to match the other
// config sources.
func (s *Source) conv(file, content string) *config.Configuration {
	base := path.Base(file)
	ext := path.Ext(base)

	return &config.Configuration{
		Path:     file,
		File:     base,
		Name:     strings.TrimSuffix(base, ext),
		Format:   strings.TrimPrefix(ext, "."),
		Content:  []byte(content),
		FullPath: file,
	}
}
