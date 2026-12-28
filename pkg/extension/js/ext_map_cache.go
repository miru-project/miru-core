package js

import (
	"sync"

	log "github.com/miru-project/miru-core/pkg/logger"
)

type ExtMapCache struct {
	sync.Map
}

var ApiPkgCache = &ExtMapCache{}

var OnExtensionUpdate func([]*ExtApi)

func (m *ExtMapCache) Load(key string) *ExtApi {
	val, _ := m.Map.Load(key)
	api, _ := val.(*ExtApi)
	return api
}
func (m *ExtMapCache) Store(key string, value *ExtApi) {
	m.Map.Store(key, value)
	m.notify()
}
func (m *ExtMapCache) SetError(key string, errString string) {
	if errString != "" {
		log.Println("Extension Error", key, errString)
	}
	if api := m.Load(key); api != nil {
		api.Ext.Error = errString
		m.notify()
	}
}

func (m *ExtMapCache) Remove(key string) {
	m.Map.Delete(key)
	// Drop the recorded cross-call state for the removed package so nothing
	// from the outgoing extension leaks into a later install.
	deleteInstanceState(key)
	m.notify()
}

func (m *ExtMapCache) notify() {
	if OnExtensionUpdate != nil {
		OnExtensionUpdate(m.GetAll())
	}
}

func (m *ExtMapCache) GetAll() []*ExtApi {
	var exts []*ExtApi
	m.Map.Range(func(key, value any) bool {
		exts = append(exts, value.(*ExtApi))
		return true
	})
	return exts
}
