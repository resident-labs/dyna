// Package engine coordinates the control plane. The runtime package wires
// the service to the store, API, box hosts and background timers.
//
// To follow a request, start with its method name in contract. For example,
// goal.item is MethodGoalItem. The table in contract/tools sets its access
// rules, and api binds the method to [Service.GoalItem]. The handler in
// goal_api.go resolves the caller and checks the request. The store applies
// the tree rules and records the events in the same transaction in store/goals.go.
//
// Events from a request use the caller's identity. Background work such as
// the check-in pass in checkin.go uses engineEvent for the engine's own events.
package engine
