package di

import (
	"context"
	"errors"
	"fmt"
	"game-api/internal/datasource"
	"game-api/internal/domain"
	"game-api/internal/web"
	"net"
	"net/http"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/fx"
)

func NewServeMux() *http.ServeMux {
	mux := http.NewServeMux()
	return mux
}

func RegisterRoute(mux *http.ServeMux, h web.GameHandlerInterface, u web.UserHandlerInterface, a web.UserAuthenticatorInterface) {

	authPostGame := http.HandlerFunc(h.PostGame)
	authCreateGame := http.HandlerFunc(h.CreateGame)
	authListGames := http.HandlerFunc(h.ListGames)
	authConnectGame := http.HandlerFunc(h.ConnectGame)
	authGetCurrentGame := http.HandlerFunc(h.GetCurrentGame)
	authGetUser := http.HandlerFunc(u.GetUser)
	authGetUserByToken := http.HandlerFunc(u.GetUserByToken)
	authGetFinishedGames := http.HandlerFunc(h.GetFinishedGames)
	authGetLeaderboard := http.HandlerFunc(h.GetLeaderboard)

	mux.Handle("POST /game/{uuid}", a.Middleware(authPostGame))
	mux.Handle("POST /game/new", a.Middleware(authCreateGame))
	mux.Handle("GET /games/available", a.Middleware(authListGames))
	mux.Handle("POST /game/connect", a.Middleware(authConnectGame))
	mux.Handle("GET /game/current", a.Middleware(authGetCurrentGame))
	mux.Handle("GET /game/finished", a.Middleware(authGetFinishedGames))
	mux.Handle("GET /game/current/{uuid}", a.Middleware(authGetCurrentGame)) // uuid as an optional path parameter
	mux.Handle("GET /user/{uuid}", a.Middleware(authGetUser))
	mux.Handle("GET /user", a.Middleware(authGetUserByToken))
	mux.Handle("GET /leaderboard", a.Middleware(authGetLeaderboard))

	mux.HandleFunc("POST /signup", u.RegisterUser)
	mux.HandleFunc("POST /login", u.AuthUser)
	mux.HandleFunc("POST /refresh-acc", u.UpdateAccessToken)
	mux.HandleFunc("POST /refresh-ref", u.UpdateRefreshToken)
}

func NewDB(lc fx.Lifecycle) (*pgxpool.Pool, error) {
	db, err := datasource.GetDB(context.Background())
	if err != nil {
		return nil, err
	}

	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			e := db.Ping(ctx)
			return e
		},
		OnStop: func(ctx context.Context) error {
			db.Close()
			return nil
		},
	})

	return db, nil
}

func NewHTTPServer(lc fx.Lifecycle, mux *http.ServeMux) *http.Server {
	port := os.Getenv("PORT")
	if len(port) == 0 {
		port = "8080"
	}
	srv := &http.Server{Addr: fmt.Sprintf(":%s", port), Handler: mux}
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			ln, err := net.Listen("tcp", srv.Addr)
			if err != nil {
				return err
			}
			fmt.Println("Starting HTTP server at", srv.Addr)
			go func() {
				if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
					fmt.Printf("HTTP server error: %v\n", err)
				}
			}()
			return nil
		},
		OnStop: func(ctx context.Context) error {
			return srv.Shutdown(ctx)
		},
	})
	return srv
}

func Injection() fx.Option {
	return fx.Provide(
		NewDB,
		domain.NewJwtProvider,
		func(db *pgxpool.Pool) domain.GameRepositoryInterface {
			return datasource.NewGameRepo(db)
		},
		func(repo domain.GameRepositoryInterface) domain.GameServiceInterface {
			return domain.NewGameService(repo, domain.Cross, domain.Nought)
		},
		func(s domain.GameServiceInterface) web.GameHandlerInterface {
			return web.NewGameHandler(s)
		},
		func(db *pgxpool.Pool) domain.TokenBlacklistRepositoryInterface {
			return &datasource.TokenBlacklistRepository{Data: db}
		},
		func(db *pgxpool.Pool) domain.UserServiceInterface {
			return &datasource.UserRepository{Data: db}
		},
		func(uSvc domain.UserServiceInterface, jwtP domain.JwtProviderInterface, jwtB domain.TokenBlacklistRepositoryInterface) domain.AuthServiceInterface {
			return &domain.AuthService{UserSvc: uSvc, JwtProvider: jwtP, JwtBlacklistProvider: jwtB}
		},
		func(svc domain.AuthServiceInterface) web.UserHandlerInterface {
			return web.NewUserHandler(svc)
		},
		func(jwtP domain.JwtProviderInterface) web.UserAuthenticatorInterface {
			return web.NewUserAuthenticator(jwtP)
		},
		NewServeMux,
		NewHTTPServer,
	)

}
