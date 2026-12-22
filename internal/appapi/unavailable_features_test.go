package appapi

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// 服务端会发的几块和契约里列的一样；契约里不写成封闭的 enum（客户端照它生成代码的，遇到不认识的值整个回答都读不了）。
func TestUnavailableFeaturesMatchTheContract(t *testing.T) {
	contract, err := openapi3.NewLoader().LoadFromFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	schema := contract.Components.Schemas["UnavailableFeature"].Value
	if len(schema.Enum) != 0 {
		t.Errorf("应是开放的清单，不写 enum：%v", schema.Enum)
	}
	listed, _ := schema.Extensions["x-extensible-enum"].([]any)
	var contracted []UnavailableFeature
	for _, value := range listed {
		name, _ := value.(string)
		contracted = append(contracted, name)
	}
	if !slices.Equal(contracted, UnavailableFeatures) {
		t.Errorf("契约里是 %v，服务端会发 %v", contracted, UnavailableFeatures)
	}
}
