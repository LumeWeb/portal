package models

import (
	"reflect"
	"testing"
)

func TestRenterSpaceRegistered(t *testing.T) {
	for _, m := range GetModels() {
		if reflect.TypeOf(m) == reflect.TypeOf(&RenterSpace{}) {
			return
		}
	}
	t.Fatal("RenterSpace is not registered in GetModels()")
}
