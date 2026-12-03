package logistics

import "slices"

const (
	stateSearching      = "Searching-for-Agent"
	stateAssigned       = "Agent-assigned"
	stateAtPickup       = "At-pickup"
	statePickedUp       = "Order-picked-up"
	stateOutForDelivery = "Out-for-delivery"
	stateAtDelivery     = "At-delivery"
	stateDelivered      = "Order-delivered"
	stateCancelled      = "Cancelled"
	stateReturning      = "RTO-Initiated"
	stateReturned       = "RTO-Delivered"
	stateDisposed       = "RTO-Disposed"

	fulfillReturnState = "RTO"
)

// moves lists what a rider may do next from each state.
var moves = map[string][]string{
	stateAssigned:       {stateAtPickup, stateCancelled},
	stateAtPickup:       {statePickedUp, stateCancelled},
	statePickedUp:       {stateOutForDelivery},
	stateOutForDelivery: {stateAtDelivery, stateReturning},
	stateAtDelivery:     {stateDelivered, stateReturning},
	stateReturning:      {stateReturned, stateDisposed},
}

func canMove(from, to string) bool { return slices.Contains(moves[from], to) }

// collected reports whether the rider has the goods.
func collected(state string) bool {
	return state == statePickedUp || state == stateOutForDelivery || state == stateAtDelivery
}

func orderState(state string, cancelled bool) string {
	switch {
	// Goods on their way back keep the order open until they reach the sender.
	case state == stateReturning:
		return "In-progress"
	case cancelled:
		return "Cancelled"
	case state == stateDelivered || state == stateReturned || state == stateDisposed:
		return "Completed"
	case state == stateSearching:
		return "Accepted"
	}
	return "In-progress"
}
