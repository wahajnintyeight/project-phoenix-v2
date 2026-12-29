package enum

type ServiceType int

const (
	// Define constants for each service type
	APIGateway ServiceType = iota
	Location
	DataCommunicator
	SocketService
	APIGatewayGRPC
	SSEService
	WorkerService
	ScraperService
)

// String provides the string representation of the ServiceType for easier debugging and logging
func (st ServiceType) String() string {
	names := [...]string{"APIGateway", "Location", "DataCommunicator", "SocketService", "APIGatewayGRPC", "SSEService", "WorkerService", "ScraperService"}
	if st < 0 || int(st) >= len(names) {
		return "Unknown"
	}
	return names[st]
}

// SocketAction names raw websocket actions for private chat rooms.
type SocketAction string

const (
	JoinChatRoom   SocketAction = "joinChatRoom"
	ChatJoinResult SocketAction = "chatJoinResult"
	ChatTyping     SocketAction = "chatTyping"
	ChatChanged    SocketAction = "chatChanged"
)
