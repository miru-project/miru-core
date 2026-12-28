package js

import (
	"embed"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"github.com/miru-project/miru-core/pkg/extension"
	log "github.com/miru-project/miru-core/pkg/logger"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/require"
	errorhandle "github.com/miru-project/miru-core/pkg/errorHandle"
)

// To complete an extension runtime, first it must compile base runtime then compile extension runtime
type ExtBaseService struct {
	// Extension program compiles into goja program
	program *goja.Program
}

// Base runtime (v1 or v2) compiles into goja program
var baseV1 *goja.Program
var baseV2 *goja.Program
var sharedRegistry *require.Registry
var fs embed.FS

// jsRoot is the root directory for JavaScript files copy from the embedded filesystem
var jsRoot string

var ExtPath string

type Ext = extension.Extension

type ExtApi struct {
	Ext     *Ext
	service *ExtBaseService
	// asyncCallBack replaces the VM in tests
	asyncCallBack func(api *ExtApi, pkg string, evalStr string) (any, error)
	// lock serialises calls; held by load() before the api becomes visible
	lock sync.Mutex
}

// Entry point of miru extension runtime
func InitRuntime(extPath string, f embed.FS) {

	exts, invalid := extension.FilterExtensions(extPath)
	for name, msg := range invalid {
		ApiPkgCache.Store(name, &ExtApi{Ext: &Ext{Name: name, Error: msg}})
		log.Println("Extension load error:", name, msg)
	}
	fs = f
	ExtPath = extPath

	jsRoot = filepath.Join(extPath, "root")

	// create js root directory if not exist
	if _, err := os.Stat(jsRoot); os.IsNotExist(err) {
		if err := os.Mkdir(jsRoot, os.ModePerm); err != nil {
			log.Println("Failed to create directory:", jsRoot)
			return
		}
	}

	// Embeded file are externel js library that need to copy to jsRoot so that
	// goja can require them as node js module
	// readEmbedFileToDisk("assets", jsRoot)
	ScriptV1 := string(errorhandle.HandleFatal(fs.ReadFile("assets/runtime_v1.js")))
	ScriptV2 := string(errorhandle.HandleFatal(fs.ReadFile("assets/runtime_v2.js")))
	baseV1 = errorhandle.HandleFatal(goja.Compile("runtime_v1.js", ScriptV1, true))
	baseV2 = errorhandle.HandleFatal(goja.Compile("runtime_v2.js", ScriptV2, true))

	sharedRegistry = require.NewRegistry()
	initModule()
	for _, ext := range exts {
		if ext.FileLang != extension.LanguageJS {
			continue
		}
		go loadExtApi(ext)
	}
}

// loadExtApi compiles ext, publishes it and runs its load() hook in the
// background. The lock is taken before the api is published, so a call that
// arrives early waits for load() instead of running on an unloaded extension.
func loadExtApi(ext *Ext) *ExtApi {
	api := &ExtApi{Ext: ext}
	source := *ext.Context
	if ext.ApiVersion != "2" {
		source = replaceClassExtendsDeclaration(source)
	}
	program, err := goja.Compile(ext.Pkg+".js", source, true)
	if err != nil {
		ext.Error = err.Error()
		log.Println("Extension load error:", ext.Pkg, "compile:", err)
		ApiPkgCache.Store(ext.Pkg, api)
		return api
	}
	api.service = &ExtBaseService{program: program}

	api.lock.Lock()
	deleteInstanceState(ext.Pkg)
	ApiPkgCache.Store(ext.Pkg, api)
	go func() {
		defer api.lock.Unlock()
		hook := "load()"
		if ext.ApiVersion != "2" {
			hook = "ext.load()"
		}
		if _, err := api.run(hook); err != nil {
			log.Println("Extension load error:", ext.Pkg, "load():", err)
			ext.Error = err.Error()
			ApiPkgCache.notify()
			return
		}
		log.Printf("Extension loaded (V%s) [JS]: %s %s", ext.ApiVersion, ext.Name, ext.Pkg)
	}()
	return api
}

// HandleReload is the JS-specific reload handler invoked by the unified
// extension watcher when a .js file changes.
func HandleReload(pkg string) {
	fileLoc := filepath.Join(ExtPath, pkg+string(extension.LanguageJS))
	if _, statErr := os.Stat(fileLoc); os.IsNotExist(statErr) {
		ApiPkgCache.Remove(pkg)
		return
	}
	f, readErr := os.ReadFile(fileLoc)
	if readErr != nil {
		log.Println("File is not a valid extension:", fileLoc)
		return
	}
	ext, parseErr := extension.ParseExtensionMetadata(string(f), pkg+string(extension.LanguageJS))
	if parseErr != nil {
		log.Println("File is not a valid extension:", fileLoc, parseErr)
		return
	}
	loadExtApi(ext)
}

// extensionClassRe matches the V1 class header; code before it on the line is
// kept, comments are not matched
var extensionClassRe = regexp.MustCompile(`(?m)^([^\n/*]*?)(?:export\s+(?:default\s+)?|module\.exports\s*=\s*)?\bclass(\s+[\w$]+)?\s+extends\s+Extension\s*\{`)

// replaceClassExtendsDeclaration publishes the V1 class as globalThis.Ext,
// keeping its name so the class body can refer to itself
func replaceClassExtendsDeclaration(jsCode string) string {
	return extensionClassRe.ReplaceAllString(jsCode, "${1}globalThis.Ext = class${2} extends Extension {")
}

func getPkgFromCache(pkg string) (*ExtApi, error) {
	api, ok := ApiPkgCache.Map.Load(pkg)
	if ok {
		return api.(*ExtApi), nil
	}
	path := filepath.Join(ExtPath, pkg+string(extension.LanguageJS))
	f, e := os.ReadFile(path)
	if e != nil {
		return nil, e
	}
	ext, e := extension.ParseExtensionMetadata(string(f), pkg+string(extension.LanguageJS))
	if e != nil {
		return nil, e
	}

	return loadExtApi(ext), nil
}
