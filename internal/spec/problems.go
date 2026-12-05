package spec

// StandardProblem defines one built-in problem error variant and its default
// HTTP status code when exposed through an HTTP binding.
type StandardProblem struct {
	Name       string
	HTTPStatus int
}

// standardProblems is the canonical table of standard problem variants shared
// by `.scn` schema metadata, HTTP response synthesis, and Go error helpers.
var standardProblems = []StandardProblem{
	{Name: "invalid_input", HTTPStatus: 400},
	{Name: "unauthorized", HTTPStatus: 401},
	{Name: "forbidden", HTTPStatus: 403},
	{Name: "not_found", HTTPStatus: 404},
	{Name: "conflict", HTTPStatus: 409},
	{Name: "failed_precondition", HTTPStatus: 412},
	{Name: "unprocessable_entity", HTTPStatus: 422},
	{Name: "precondition_required", HTTPStatus: 428},
	{Name: "rate_limited", HTTPStatus: 429},
	{Name: "unavailable", HTTPStatus: 503},
	{Name: "timeout", HTTPStatus: 504},
}

var standardProblemStatusByName = func() map[string]int {
	index := make(map[string]int, len(standardProblems))
	for _, entry := range standardProblems {
		index[entry.Name] = entry.HTTPStatus
	}
	return index
}()

// StandardProblemHTTPStatus returns the default HTTP status code for a
// standard problem variant name.
func StandardProblemHTTPStatus(name string) (int, bool) {
	status, ok := standardProblemStatusByName[name]
	return status, ok
}

// StandardProblemNames returns the canonical list of standard problem names.
func StandardProblemNames() []string {
	names := make([]string, len(standardProblems))
	for index, entry := range standardProblems {
		names[index] = entry.Name
	}
	return names
}
