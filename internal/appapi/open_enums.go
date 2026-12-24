package appapi

// 契约里开放的清单（x-extensible-enum，以后会加值）不生成常量：客户端按字符串读，服务端会发的只在这里（或者别的包的常量）写一处，
// 和契约对不上时测试会失败（open_enums_test.go、appserver 的 TestOpenEnumsMatchTheContract）。

// 会因为库打不开而单独关掉的几块（契约的 UnavailableFeature）。
const (
	UnavailableFeatureConnectors UnavailableFeature = "connectors"
	UnavailableFeatureResearch   UnavailableFeature = "research"
	UnavailableFeatureExpenses   UnavailableFeature = "expenses"
)

// UnavailableFeatures 是全部（顺序和契约一样）。
var UnavailableFeatures = []UnavailableFeature{UnavailableFeatureConnectors, UnavailableFeatureResearch, UnavailableFeatureExpenses}

// 现在看不到、不知道结果的（别的状态是存着的常量，原样给）。
const (
	ChangeStateUnknown       ChangeState       = "unknown" // 存它的库关着、记录没有了
	ConfirmationStateUnknown ConfirmationState = "unknown" // 很早以前的，没有记下结果
)

// 稳定的错误码（契约里是开放的清单，常量只在这里定义一处）。
const (
	ErrorCodeUnauthorized            ErrorCode = "unauthorized"
	ErrorCodeTokenExpired            ErrorCode = "token_expired"
	ErrorCodeInvalidToken            ErrorCode = "invalid_token"
	ErrorCodeForbidden               ErrorCode = "forbidden"
	ErrorCodeNotFound                ErrorCode = "not_found"
	ErrorCodeValidationFailed        ErrorCode = "validation_failed"
	ErrorCodeConflict                ErrorCode = "conflict"
	ErrorCodeRateLimited             ErrorCode = "rate_limited"
	ErrorCodePendingApproval         ErrorCode = "pending_approval"
	ErrorCodeAccountDisabled         ErrorCode = "account_disabled"
	ErrorCodePairingCodeInvalid      ErrorCode = "pairing_code_invalid"
	ErrorCodePairingCodeExpired      ErrorCode = "pairing_code_expired"
	ErrorCodePairingAttemptsExceeded ErrorCode = "pairing_attempts_exceeded"
	ErrorCodeUpgradeRequired         ErrorCode = "upgrade_required"
	ErrorCodeNotImplemented          ErrorCode = "not_implemented"
	ErrorCodeFeatureUnavailable      ErrorCode = "feature_unavailable"
	ErrorCodeGenerationFailed        ErrorCode = "generation_failed"
	ErrorCodeConnectorUnsupported    ErrorCode = "connector_unsupported"
	ErrorCodeConnectorUnreachable    ErrorCode = "connector_unreachable"
	ErrorCodeHardBudgetReached       ErrorCode = "hard_budget_reached"
	ErrorCodeMonthlyBudgetReached    ErrorCode = "monthly_budget_reached"
	ErrorCodeHardUnavailable         ErrorCode = "hard_unavailable"
	ErrorCodeAccountClosing          ErrorCode = "account_closing"
	ErrorCodeInternal                ErrorCode = "internal"
)

// ErrorCodes 是全部（顺序和契约一样）：发出去的都要在里面。
var ErrorCodes = []ErrorCode{ErrorCodeUnauthorized, ErrorCodeTokenExpired, ErrorCodeInvalidToken, ErrorCodeForbidden, ErrorCodeNotFound, ErrorCodeValidationFailed, ErrorCodeConflict, ErrorCodeRateLimited, ErrorCodePendingApproval, ErrorCodeAccountDisabled, ErrorCodePairingCodeInvalid, ErrorCodePairingCodeExpired, ErrorCodePairingAttemptsExceeded, ErrorCodeUpgradeRequired, ErrorCodeNotImplemented, ErrorCodeFeatureUnavailable, ErrorCodeGenerationFailed, ErrorCodeConnectorUnsupported, ErrorCodeConnectorUnreachable, ErrorCodeHardBudgetReached, ErrorCodeMonthlyBudgetReached, ErrorCodeHardUnavailable, ErrorCodeAccountClosing, ErrorCodeInternal}
