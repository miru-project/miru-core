package db

import (
	"context"
	"errors"
	"log"
	"sync"

	"github.com/miru-project/miru-core/ent"
	"github.com/miru-project/miru-core/ent/appsetting"
	"github.com/miru-project/miru-core/ent/extensionreposetting"
	"github.com/miru-project/miru-core/ext"
)

var appSettings AppSetting

type AppSetting struct {
	setting sync.Map
}

func (a *AppSetting) init() {
	settings, _ := ext.EntClient().AppSetting.Query().All(context.Background())
	for _, setting := range settings {
		a.setting.Store(setting.Key, setting.Value)
	}
}

// Load a setting from setting cache
func (a *AppSetting) load(key string) (string, error) {
	setting, ok := a.setting.Load(key)
	if !ok {
		return "", errors.New("setting not found")
	}
	return setting.(string), nil
}

// Load all settings from setting cache
func (a *AppSetting) loadAll() ([]*ent.AppSetting, error) {
	entries := make([]*ent.AppSetting, 0)
	a.setting.Range(func(key, value any) bool {
		entries = append(entries, &ent.AppSetting{
			Key:   key.(string),
			Value: value.(string),
		})
		return true
	})
	return entries, nil
}

func (a *AppSetting) save(key string, value string) error {
	a.setting.Store(key, value)
	return a.saveToDb(key, value)
}

func (a *AppSetting) saveToDb(key string, value string) error {
	// Check if the key already exists
	existing, e := ext.EntClient().AppSetting.Query().Where(appsetting.Key(key)).Only(context.Background())
	if e != nil && !ent.IsNotFound(e) {
		return e
	}

	if existing != nil {
		// Update the existing record
		if _, e = existing.Update().SetValue(value).Save(context.Background()); e != nil {
			return e
		}

	} else {
		// Create a new record
		if _, e = ext.EntClient().AppSetting.Create().SetKey(key).SetValue(value).Save(context.Background()); e != nil {
			return e
		}
	}
	return nil
}

func (a *AppSetting) saveAll(settings map[string]string) []error {
	err := make([]error, 0)
	for key, value := range settings {
		a.setting.Store(key, value)
		if e := a.saveToDb(key, value); e != nil {
			err = append(err, e)
		}
	}
	return err
}

func (a *AppSetting) Delete(key string) error {
	a.setting.Delete(key)
	return nil
}

// defaultRepoKey marks that the default repository was offered once.
const defaultRepoKey = "default_repo_initialized"

// initDefaultRepository adds the default repository on the first run only, so
// that it stays away once the user deletes it.
func initDefaultRepository() error {
	if _, e := appSettings.load(defaultRepoKey); e == nil {
		return nil
	}
	repos, e := GetAllRepositories()
	if e != nil {
		return e
	}
	if len(repos) == 0 {
		if e := SetDefaultRepository(); e != nil {
			return e
		}
	}
	return appSettings.save(defaultRepoKey, "true")
}

func SetDefaultRepository() error {
	return SetRepository("Miru AlphaExtension", "https://raw.githubusercontent.com/appdevelpo/repo/master/index.json")
}

func SetRepository(name string, url string) error {
	return ext.EntClient().ExtensionRepoSetting.Create().SetName(name).
		SetLink(url).OnConflict().UpdateNewValues().
		Exec(context.Background())
}

// RemoveExtensionRepo deletes the single repository whose link matches url.
// The predicate is mandatory: Delete().Where() without one deletes every row,
// which silently wipes all other configured repositories.
func RemoveExtensionRepo(url string) error {
	_, e := ext.EntClient().ExtensionRepoSetting.Delete().
		Where(extensionreposetting.LinkEQ(url)).
		Exec(context.Background())
	return e
}

func GetAllAPPSettings() ([]*ent.AppSetting, error) {
	return appSettings.loadAll()
}

func GetAPPSetting(key string) (string, error) {
	return appSettings.load(key)
}

func SetAppSettings(settings map[string]string) []error {
	return appSettings.saveAll(settings)
}
func SetAppSetting(key string, value string) error {
	return appSettings.save(key, value)
}

func GetAllRepositories() ([]*ent.ExtensionRepoSetting, error) {
	return ext.EntClient().ExtensionRepoSetting.Query().All(context.Background())
}

// ReloadAppSettings drops the cache after a restore wrote the table directly.
func ReloadAppSettings() {
	appSettings.setting.Clear()
	appSettings.init()
}

func Initialize() {
	appSettings.init()

	if e := initDefaultRepository(); e != nil {
		log.Println("Failed to set default extension repository:", e)
	}
}
