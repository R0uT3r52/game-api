package domain

import (
	"context"
	"time"
)

type GameRepositoryInterface interface {
	Save(ctx context.Context, game *Session) error
	Load(ctx context.Context, uuid string) (*Session, error)
	LoadForUpdate(ctx context.Context, uuid string) (*Session, error)
	WithTx(ctx context.Context, fn func(txRepo GameRepositoryInterface) error) error
	ListAvailable(ctx context.Context) ([]Session, error)
	ConnectPlayer(ctx context.Context, gameUUID, player2UUID string) error
	GetCurrentGames(ctx context.Context, gameUUID, playerUUID string) ([]Session, error)
	GetFinishedGames(ctx context.Context, playerUUID string) ([]Session, error)
	GetLeaderboard(ctx context.Context, limit int64) ([]LeaderBoard, error)
}

type TokenBlacklistRepositoryInterface interface {
	AddToBlacklist(ctx context.Context, jti string, expires_at time.Time) error
	IsBlacklisted(ctx context.Context, jti string) (bool, error)
	DeleteExpired(ctx context.Context) error
}

type GameServiceInterface interface {
	MakeAiMove(ctx context.Context, uuid string) (*Session, error)
	MakeMove(ctx context.Context, gameUUID, playerUUID string, newField Field) (*Session, error)
	ValidateField(ctx context.Context, uuid string, newField Field) error
	CheckGameEnd(s *Session) (isEnded bool, winner int)
	CreateGame(ctx context.Context, p1 string, withBot bool) (id string, err error)
	GetAvailableGames(ctx context.Context) ([]Session, error)
	GetCurrentGames(ctx context.Context, gameUUID, playerUUID string) ([]Session, error)
	GetFinishedGames(ctx context.Context, playerUUID string) ([]Session, error)
	GetLeaderboard(ctx context.Context, limit int64) ([]LeaderBoard, error)
	Connect(ctx context.Context, p2UUID, gameUUID string) error
}

type UserServiceInterface interface {
	GetUser(ctx context.Context, uuid string) (*User, error)
	GetUserByLogin(ctx context.Context, login string) (*User, error)
	SaveUser(ctx context.Context, u User) error
}

type JwtProviderInterface interface {
	GenerateAccessToken(user *User) (string, error)
	GenerateRefreshToken(user *User) (string, error)

	ValidateAccessToken(token string) error
	ValidateRefreshToken(token string) error

	GetUUIDFromToken(token string) (string, error)
	GetJTIFromToken(token string) (string, error)
	GetEXPFromToken(token string) (time.Time, error)
}

type AuthServiceInterface interface {
	Register(ctx context.Context, req SignUpRequest) error
	Authorize(ctx context.Context, jwtReq *JwtRequest) (jwtRep *JwtResponse, err error)
	GetUser(ctx context.Context, uuid string) (*User, error)
	UpdateAccessToken(ctx context.Context, refreshToken string) (*JwtResponse, error)
	UpdateRefreshToken(ctx context.Context, refreshToken string) (*JwtResponse, error)
}
