package show

import "k8s.io/klog/v2"

// client-go logs complete HTTP responses at -v=10 and prefixes of them at
// -v=8/9. A Secret GET returns all its keys, even for a single env variable.
// Install the filter at startup, before any API client starts logging.
func init() { klog.SetLogFilter(apiLogFilter{}) }

type apiLogFilter struct{}

func (apiLogFilter) Filter(args []any) []any { return args }

func (apiLogFilter) FilterS(message string, fields []any) (string, []any) {
	return message, fields
}

func (apiLogFilter) FilterF(format string, args []any) (string, []any) {
	// rest.glogBody uses these two formats for text and hex dumps. Its
	// arguments have no request context and the dump can already be truncated.
	if len(args) == 2 && args[0] == "Response Body" && (format == "%s: %s" || format == "%s:\n%s") {
		return "Response Body: <omitted>", nil
	}
	return format, args
}
