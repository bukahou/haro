package appapi

// 会因为库打不开而单独关掉的几块（契约的 UnavailableFeature）。契约里这个清单是开放的（以后会加），不生成常量：只在这里写一处，
// 和契约的 x-extensible-enum 对不上时测试会失败。
const (
	UnavailableFeatureConnectors UnavailableFeature = "connectors"
	UnavailableFeatureResearch   UnavailableFeature = "research"
	UnavailableFeatureExpenses   UnavailableFeature = "expenses"
)

// UnavailableFeatures 是全部（顺序和契约一样）。
var UnavailableFeatures = []UnavailableFeature{UnavailableFeatureConnectors, UnavailableFeatureResearch, UnavailableFeatureExpenses}
