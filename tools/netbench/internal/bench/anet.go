package bench

// anetScenarios are the scenarios of the anet stack (section 8.3 of the
// connectivity specification); see anet_scenarios.go.
var anetScenarios = map[string]func(*Env, string, Options) error{}
