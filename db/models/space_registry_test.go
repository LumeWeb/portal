package models

import (
	"reflect"
	"testing"
)

func TestSpaceRegistryRegistered(t *testing.T) {
	for _, m := range GetModels() {
		if reflect.TypeOf(m) == reflect.TypeOf(&SpaceRegistry{}) {
			return
		}
	}
	t.Fatal("SpaceRegistry is not registered in GetModels()")
}