package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"game-api/internal/domain"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type MockRepo struct {
	mu                   sync.Mutex
	Data                 sync.Map
	Latency              time.Duration // DB latency imitation
	Leaderboard          []domain.LeaderBoard
	LeaderboardErr       error
	LastLeaderboardLimit int64
}

func (m *MockRepo) Save(ctx context.Context, game *domain.Session) error {
	if m.Latency > 0 {
		time.Sleep(m.Latency)
	}
	m.Data.Store(game.UUID, *game)
	return nil
}

func (m *MockRepo) ConnectPlayer(ctx context.Context, gameUUID, player2UUID string) error {
	if m.Latency > 0 {
		time.Sleep(m.Latency)
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	val, ok := m.Data.Load(gameUUID)
	if !ok {
		return &domain.GameNotFoundError{UUID: gameUUID}
	}
	s := val.(domain.Session)
	if s.Status != domain.Waiting {
		return domain.ErrGameAlreadyStarted
	}
	if s.Player1UUID == player2UUID {
		return domain.ErrUserAlreadyInGame
	}
	s.Player2UUID = player2UUID
	s.Status = domain.Turn
	s.Player2Sign = domain.Nought
	m.Data.Store(gameUUID, s)
	return nil
}

func (m *MockRepo) Load(ctx context.Context, uuid string) (*domain.Session, error) {
	if m.Latency > 0 {
		time.Sleep(m.Latency)
	}
	session, ok := m.Data.Load(uuid)
	if !ok {
		return nil, &domain.GameNotFoundError{UUID: uuid}
	}
	s := session.(domain.Session)
	return &s, nil
}

func (m *MockRepo) LoadForUpdate(ctx context.Context, uuid string) (*domain.Session, error) {
	return m.Load(ctx, uuid)
}

func (m *MockRepo) WithTx(ctx context.Context, fn func(txRepo domain.GameRepositoryInterface) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return fn(m)
}

func (m *MockRepo) ListAvailable(ctx context.Context) ([]domain.Session, error) {
	ans := make([]domain.Session, 0)
	m.Data.Range(func(key any, value any) bool {
		s := value.(domain.Session)
		if s.Status == domain.Waiting {
			ans = append(ans, s)
		}
		return true
	})
	return ans, nil
}

func (m *MockRepo) GetCurrentGames(ctx context.Context, gameUUID, playerUUID string) ([]domain.Session, error) {
	ans := make([]domain.Session, 0)

	m.Data.Range(func(key, value any) bool {
		s := value.(domain.Session)
		if s.UUID == gameUUID {
			ans = append(ans, s)
		}
		return true
	})

	if len(ans) == 0 {
		return nil, &domain.GameNotFoundError{UUID: gameUUID}
	}

	clear(ans)
	ans = ans[:0:1]

	m.Data.Range(func(key any, value any) bool {
		s := value.(domain.Session)
		if (s.Player1UUID == playerUUID || s.Player2UUID == playerUUID) && (gameUUID == "" || s.UUID == gameUUID) {
			ans = append(ans, s)
		}
		return true
	})

	return ans, nil
}

func (m *MockRepo) GetLeaderboard(ctx context.Context, limit int64) ([]domain.LeaderBoard, error) {
	m.LastLeaderboardLimit = limit
	if m.LeaderboardErr != nil {
		return nil, m.LeaderboardErr
	}
	if m.Leaderboard != nil {
		if int64(len(m.Leaderboard)) < limit {
			return m.Leaderboard, nil
		}
		return m.Leaderboard[:limit], nil
	}
	return []domain.LeaderBoard{}, nil
}

func (m *MockRepo) GetFinishedGames(ctx context.Context, playerUUID string) ([]domain.Session, error) {
	ans := make([]domain.Session, 0)

	m.Data.Range(func(key, value any) bool {
		s := value.(domain.Session)
		if (s.Player1UUID == playerUUID || s.Player2UUID == playerUUID) && s.Status != domain.Waiting {
			ans = append(ans, s)
		}
		return true
	})

	return ans, nil
}

func (m *MockRepo) GetUser(ctx context.Context, uuid string) (*domain.User, error) {
	return nil, nil
}

type MockAuthenticator struct{}

func (a *MockAuthenticator) Middleware(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userUUID := r.Header.Get("X-Test-User")
		if userUUID == "" {
			userUUID = "test-user-uuid"
		}
		ctx := context.WithValue(r.Context(), UserUUIDKey, userUUID)
		h.ServeHTTP(w, r.WithContext(ctx))
	})
}

func createTestServer(repo domain.GameRepositoryInterface) *httptest.Server {
	service := domain.NewGameService(repo, domain.Cross, domain.Nought)
	gameHandler := NewGameHandler(service)
	auth := &MockAuthenticator{}
	mux := http.NewServeMux()
	mux.Handle("POST /game/{uuid}", auth.Middleware(http.HandlerFunc(gameHandler.PostGame)))
	mux.Handle("POST /game/connect", auth.Middleware(http.HandlerFunc(gameHandler.ConnectGame)))
	return httptest.NewServer(mux)
}

func TestRace_ConcurrentConnect(t *testing.T) {
	ctx := context.Background()
	repo := &MockRepo{Latency: 5 * time.Millisecond}
	ts := createTestServer(repo)
	defer ts.Close()

	gameUUID := "race-connect-game"

	if err := repo.Save(ctx, &domain.Session{
		UUID:        gameUUID,
		Status:      domain.Waiting,
		Player1UUID: "host-player",
		Player1Sign: domain.Cross,
	}); err != nil {
		t.Fatalf("Failed to save session: %v", err)
	}

	const totalPlayers = 10
	var wg sync.WaitGroup
	wg.Add(totalPlayers)

	// channel to start goroutines at the same time
	start := make(chan struct{})

	var mu sync.Mutex
	var successCount int
	var rejectCount int

	for i := range totalPlayers {
		playerID := fmt.Sprintf("guest-player-%d", i)

		go func(player string) {
			defer wg.Done()

			body, _ := json.Marshal(ConnectGameRequest{GameUUID: gameUUID})
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/game/connect", bytes.NewBuffer(body))
			// Simulate different users
			req.Header.Set("X-Test-User", fmt.Sprintf("guest-player-%d", i))

			<-start

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("Error on req: %v", err)
				return
			}
			defer func() {
				_ = resp.Body.Close()
			}()

			mu.Lock()
			switch resp.StatusCode {
			case http.StatusOK:
				successCount++
			case http.StatusBadRequest:
				rejectCount++
			default:
				t.Errorf("Unknown status code: %d", resp.StatusCode)
			}
			mu.Unlock()
		}(playerID)
	}

	// start all goroutines
	close(start)
	wg.Wait()

	if successCount != 1 {
		t.Errorf("Race condition: successfully connected players: %d. Rejected: %d",
			successCount, rejectCount)
	}

	session, err := repo.Load(ctx, gameUUID)
	if err != nil {
		t.Fatalf("Unable to load game: %v", err)
	}
	if session.Status != domain.Turn {
		t.Errorf("Expected TurnStatus (%d), got %d", domain.Turn, session.Status)
	}
	if session.Player2UUID == "" {
		t.Errorf("Expected Player2UUID")
	}
}

func TestRace_ConcurrentMove(t *testing.T) {
	ctx := context.Background()
	repo := &MockRepo{Latency: 5 * time.Millisecond}
	ts := createTestServer(repo)
	defer ts.Close()

	gameUUID := "race-move-game"

	// Player1 turn
	if err := repo.Save(ctx, &domain.Session{
		UUID:            gameUUID,
		Status:          domain.Turn,
		Player1UUID:     "player-1",
		Player2UUID:     "player-2",
		CurrentTurnUUID: "player-1",
		Player1Sign:     domain.Cross,
		Player2Sign:     domain.Nought,
		F:               domain.Field{},
	}); err != nil {
		t.Fatalf("Failed to save session: %v", err)
	}

	moveA := domain.Field{Grid: [3][3]int{{domain.Cross, 0, 0}, {0, 0, 0}, {0, 0, 0}}}
	moveB := domain.Field{Grid: [3][3]int{{0, domain.Cross, 0}, {0, 0, 0}, {0, 0, 0}}}

	moves := []domain.Field{moveA, moveB}

	var wg sync.WaitGroup
	wg.Add(len(moves))

	start := make(chan struct{})

	var mu sync.Mutex
	var successCount int
	var failCount int

	for _, move := range moves {
		go func(f domain.Field) {
			defer wg.Done()

			body, _ := json.Marshal(MoveRequest{Field: f.Grid})
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/game/"+gameUUID, bytes.NewBuffer(body))
			// Simulate player-1 making moves
			req.Header.Set("X-Test-User", "player-1")

			<-start

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("Err sending req: %v", err)
				return
			}
			defer func() {
				_ = resp.Body.Close()
			}()

			mu.Lock()
			if resp.StatusCode == http.StatusOK {
				successCount++
			} else {
				failCount++
			}
			mu.Unlock()
		}(move)
	}

	close(start)
	wg.Wait()

	if successCount != 1 {
		t.Errorf("Race condition: %d turns made (expected 1). Отклонено: %d",
			successCount, failCount)
	}

	session, err := repo.Load(ctx, gameUUID)
	if err != nil {
		t.Fatalf("Error loading game: %v", err)
	}

	crossCount := 0
	for i := 0; i < 3; i++ {
		for j := 0; j < 3; j++ {
			if session.F.Grid[i][j] == domain.Cross {
				crossCount++
			}
		}
	}

	if crossCount != 1 {
		t.Errorf("Expected 1 cross, got %d", crossCount)
	}

	if session.CurrentTurnUUID != "player-2" {
		t.Errorf("Must be 'player-2' turn, but got %s turn", session.CurrentTurnUUID)
	}
}

func TestGameHandlers(t *testing.T) {
	repo := &MockRepo{}
	service := domain.NewGameService(repo, domain.Cross, domain.Nought)
	gameHandler := NewGameHandler(service)
	auth := &MockAuthenticator{}

	mux := http.NewServeMux()
	mux.Handle("POST /game/new", auth.Middleware(http.HandlerFunc(gameHandler.CreateGame)))
	mux.Handle("GET /games/available", auth.Middleware(http.HandlerFunc(gameHandler.ListGames)))
	mux.Handle("POST /game/connect", auth.Middleware(http.HandlerFunc(gameHandler.ConnectGame)))
	mux.Handle("GET /game/current", auth.Middleware(http.HandlerFunc(gameHandler.GetCurrentGame)))
	mux.Handle("GET /game/current/{uuid}", auth.Middleware(http.HandlerFunc(gameHandler.GetCurrentGame)))

	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 1. CreateGame
	createReq, _ := json.Marshal(CreateGameRequest{IsWithBot: false})
	resp, err := http.Post(ts.URL+"/game/new", "application/json", bytes.NewBuffer(createReq))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("CreateGame failed: status %v, err %v", resp.StatusCode, err)
	}
	var createResp TokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&createResp); err != nil {
		t.Fatalf("Failed to decode create response: %v", err)
	}
	_ = resp.Body.Close()
	if createResp.UUID == "" {
		t.Fatalf("Expected non-empty game UUID")
	}

	// 2. ListGames
	resp, err = http.Get(ts.URL + "/games/available")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("ListGames failed: status %v, err %v", resp.StatusCode, err)
	}
	var games []GameModel
	if err := json.NewDecoder(resp.Body).Decode(&games); err != nil {
		t.Fatalf("Failed to decode games: %v", err)
	}
	_ = resp.Body.Close()
	if len(games) != 1 || games[0].UUID != createResp.UUID {
		t.Errorf("Expected 1 available game, got %v", len(games))
	}

	// 3. ConnectGame (as a second player)
	connReq, _ := json.Marshal(ConnectGameRequest{GameUUID: createResp.UUID})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/game/connect", bytes.NewBuffer(connReq))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-User", "player2-uuid")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("ConnectGame failed: status %v, err %v", resp.StatusCode, err)
	}
	_ = resp.Body.Close()

	// 4. Duplicate ConnectGame (Game already started)
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/game/connect", bytes.NewBuffer(connReq))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-User", "player3-uuid")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected 400 Bad Request on duplicate connect, got status %v", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// 4.1 Self-connect by the creator (host joining own game)
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/game/connect", bytes.NewBuffer(connReq))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req) // no X-Test-User -> creator = test-user-uuid
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected 400 Bad Request on self-connect, got status %v", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// 5. GetCurrentGame
	// req, _ := http.NewRequest(http.MethodGet, ts.URL+"/game/current", bytes.NewBuffer(connReq))
	resp, err = http.Get(ts.URL + "/game/current/" + createResp.UUID)
	// resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GetCurrentGame failed: status %v, err %v", resp.StatusCode, err)
	}
	var currentGames []GameModel
	if err := json.NewDecoder(resp.Body).Decode(&currentGames); err != nil {
		t.Fatalf("Failed to decode current games: %v", err)
	}
	_ = resp.Body.Close()
	if len(currentGames) != 1 {
		t.Errorf("Expected 1 active game, got %v", len(currentGames))
	}
}

func TestGameHandlerErrorBranches(t *testing.T) {
	ctx := context.Background()
	repo := &MockRepo{}
	service := domain.NewGameService(repo, domain.Cross, domain.Nought)
	gameHandler := NewGameHandler(service)
	auth := &MockAuthenticator{}

	mux := http.NewServeMux()
	mux.Handle("POST /game/new", auth.Middleware(http.HandlerFunc(gameHandler.CreateGame)))
	mux.Handle("GET /games/available", auth.Middleware(http.HandlerFunc(gameHandler.ListGames)))
	mux.Handle("POST /game/connect", auth.Middleware(http.HandlerFunc(gameHandler.ConnectGame)))
	mux.Handle("GET /game/current", auth.Middleware(http.HandlerFunc(gameHandler.GetCurrentGame)))
	mux.Handle("GET /game/current/{uuid}", auth.Middleware(http.HandlerFunc(gameHandler.GetCurrentGame)))
	mux.Handle("POST /game/{uuid}", auth.Middleware(http.HandlerFunc(gameHandler.PostGame)))

	ts := httptest.NewServer(mux)
	defer ts.Close()

	// Invalid JSON body
	badJSON := bytes.NewBuffer([]byte(`{invalid-json`))
	resp, _ := http.Post(ts.URL+"/game/new", "application/json", badJSON)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected 400 Bad Request on invalid JSON in CreateGame, got %d", resp.StatusCode)
	}

	badJSON = bytes.NewBuffer([]byte(`{invalid-json`))
	resp, _ = http.Post(ts.URL+"/game/connect", "application/json", badJSON)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected 400 Bad Request on invalid JSON in ConnectGame, got %d", resp.StatusCode)
	}

	resp, _ = http.Get(ts.URL + "/game/current/123123r53ot")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("Expected 404 Not Found on invalid path value in GetCurrentGame, got %d", resp.StatusCode)
	}

	badJSON = bytes.NewBuffer([]byte(`{invalid-json`))
	resp, _ = http.Post(ts.URL+"/game/nonexistent-id", "application/json", badJSON)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected 400 Bad Request on invalid JSON in PostGame, got %d", resp.StatusCode)
	}

	// PostGame GameNotFoundError (404)
	validMove, _ := json.Marshal(MoveRequest{Field: [3][3]int{{domain.Cross, 0, 0}, {0, 0, 0}, {0, 0, 0}}})
	resp, _ = http.Post(ts.URL+"/game/nonexistent-id", "application/json", bytes.NewBuffer(validMove))
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("Expected 404 Not Found on nonexistent game PostGame, got %d", resp.StatusCode)
	}

	// PostGame ValidationError (400)
	gID, _ := service.CreateGame(ctx, "test-user-uuid", false)
	_ = service.Connect(ctx, "p2", gID)
	// Invalid move (changing 2 cells)
	invalidMove, _ := json.Marshal(MoveRequest{Field: [3][3]int{{domain.Cross, domain.Cross, 0}, {0, 0, 0}, {0, 0, 0}}})
	resp, _ = http.Post(ts.URL+"/game/"+gID, "application/json", bytes.NewBuffer(invalidMove))
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected 400 Bad Request on invalid move, got %d", resp.StatusCode)
	}

	// ConnectGame GameNotFoundError (404)
	missingConnect, _ := json.Marshal(ConnectGameRequest{GameUUID: "00000000-0000-0000-0000-000000000000"})
	resp, _ = http.Post(ts.URL+"/game/connect", "application/json", bytes.NewBuffer(missingConnect))
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("Expected 404 Not Found on nonexistent game ConnectGame, got %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// ConnectGame ValidationError (400)
	valRepo := &MockErrValGameService{}
	valHandler := NewGameHandler(valRepo)
	rec := httptest.NewRecorder()
	badConnect, _ := json.Marshal(ConnectGameRequest{GameUUID: "not-a-uuid"})
	req := httptest.NewRequest(http.MethodPost, "/game/connect", bytes.NewBuffer(badConnect))
	valHandler.ConnectGame(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("Expected 400 Bad Request on ValidationError in ConnectGame, got %d", rec.Code)
	}
}

type MockErrValGameService struct {
	MockErrGameService
}

func (m *MockErrValGameService) Connect(ctx context.Context, p2UUID, gameUUID string) error {
	return &domain.ValidationError{Message: "invalid game uuid"}
}

type MockErrGameService struct{}

func (m *MockErrGameService) MakeAiMove(ctx context.Context, uuid string) (*domain.Session, error) {
	return nil, errors.New("service err")
}
func (m *MockErrGameService) MakeMove(ctx context.Context, gameUUID, playerUUID string, newField domain.Field) (*domain.Session, error) {
	return nil, errors.New("service err")
}
func (m *MockErrGameService) ValidateField(ctx context.Context, uuid string, newField domain.Field) error {
	return errors.New("service err")
}
func (m *MockErrGameService) CheckGameEnd(s *domain.Session) (bool, int) {
	return false, 0
}
func (m *MockErrGameService) CreateGame(ctx context.Context, p1 string, withBot bool) (string, error) {
	return "", errors.New("service err")
}
func (m *MockErrGameService) GetAvailableGames(ctx context.Context) ([]domain.Session, error) {
	return nil, errors.New("service err")
}
func (m *MockErrGameService) GetCurrentGames(ctx context.Context, gameUUID, playerUUID string) ([]domain.Session, error) {
	return nil, errors.New("service err")
}
func (m *MockErrGameService) GetFinishedGames(ctx context.Context, playerUUID string) ([]domain.Session, error) {
	return nil, errors.New("service err")
}
func (m *MockErrGameService) GetLeaderboard(ctx context.Context, limit int64) ([]domain.LeaderBoard, error) {
	return nil, errors.New("service err")
}
func (m *MockErrGameService) Connect(ctx context.Context, p2UUID, gameUUID string) error {
	return errors.New("service err")
}

func TestGameHandlerServiceErrors(t *testing.T) {
	errSvc := &MockErrGameService{}
	handler := NewGameHandler(errSvc)
	auth := &MockAuthenticator{}

	mux := http.NewServeMux()
	mux.Handle("POST /game/new", auth.Middleware(http.HandlerFunc(handler.CreateGame)))
	mux.Handle("GET /games/available", auth.Middleware(http.HandlerFunc(handler.ListGames)))
	mux.Handle("POST /game/connect", auth.Middleware(http.HandlerFunc(handler.ConnectGame)))
	mux.Handle("GET /game/current", auth.Middleware(http.HandlerFunc(handler.GetCurrentGame)))
	mux.Handle("GET /game/current/{uuid}", auth.Middleware(http.HandlerFunc(handler.GetCurrentGame)))
	mux.Handle("POST /game/{uuid}", auth.Middleware(http.HandlerFunc(handler.PostGame)))
	mux.Handle("GET /game/finished", auth.Middleware(http.HandlerFunc(handler.GetFinishedGames)))
	mux.Handle("GET /leaderboard", auth.Middleware(http.HandlerFunc(handler.GetLeaderboard)))
	ts := httptest.NewServer(mux)
	defer ts.Close()

	body, _ := json.Marshal(CreateGameRequest{})
	resp, _ := http.Post(ts.URL+"/game/new", "application/json", bytes.NewBuffer(body))
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("Expected 500 for CreateGame error, got %d", resp.StatusCode)
	}

	resp, _ = http.Get(ts.URL + "/games/available")
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("Expected 500 for ListGames error, got %d", resp.StatusCode)
	}

	body, _ = json.Marshal(ConnectGameRequest{})
	resp, _ = http.Post(ts.URL+"/game/connect", "application/json", bytes.NewBuffer(body))
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("Expected 500 for ConnectGame error, got %d", resp.StatusCode)
	}

	// req, _ := http.NewRequest(http.MethodGet, ts.URL+"/game/current"+"/", bytes.NewBuffer(body))
	resp, _ = http.Get(ts.URL + "/game/current")
	// resp, _ = http.DefaultClient.Do(req)
	// t.Logf("---------------- Resp status code: %d", resp.StatusCode)
	if resp.StatusCode != http.StatusBadRequest { // err != nil in GetCurrentGames returns 400
		t.Errorf("Expected 400 for GetCurrentGame error, got %d", resp.StatusCode)
	}

	body, _ = json.Marshal(MoveRequest{})
	resp, _ = http.Post(ts.URL+"/game/some-id", "application/json", bytes.NewBuffer(body))
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("Expected 500 for PostGame error, got %d", resp.StatusCode)
	}
	resp, _ = http.Get(ts.URL + "/game/finished")
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("Expected 500 for GetFinishedGames error, got %d", resp.StatusCode)
	}
	resp, _ = http.Get(ts.URL + "/leaderboard")
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("Expected 500 for GetLeaderboard error, got %d", resp.StatusCode)
	}
}

func TestGetFinishedGamesHandler(t *testing.T) {
	ctx := context.Background()
	repo := &MockRepo{}
	svc := domain.NewGameService(repo, domain.Cross, domain.Nought)
	handler := NewGameHandler(svc)
	auth := &MockAuthenticator{}

	now := time.Now().Truncate(time.Millisecond)
	if err := repo.Save(ctx, &domain.Session{
		UUID:        "finished-1",
		Player1UUID: "test-user-uuid",
		Player2UUID: "other-user",
		Status:      domain.Win,
		WinnerUUID:  "test-user-uuid",
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("Failed to save session: %v", err)
	}
	if err := repo.Save(ctx, &domain.Session{
		UUID:        "active-1",
		Player1UUID: "test-user-uuid",
		Player2UUID: "other-user",
		Status:      domain.Waiting,
		CreatedAt:   now,
	}); err != nil {
		t.Fatalf("Failed to save session: %v", err)
	}

	mux := http.NewServeMux()
	mux.Handle("GET /game/finished", auth.Middleware(http.HandlerFunc(handler.GetFinishedGames)))
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 1. Success 200 with finished games
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/game/finished", nil)
	req.Header.Set("X-Test-User", "test-user-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Request failed: %v", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 OK, got %d", resp.StatusCode)
	}

	var games []GameModel
	if err := json.NewDecoder(resp.Body).Decode(&games); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}
	if len(games) != 1 {
		t.Fatalf("Expected 1 finished game, got %d", len(games))
	}
	if games[0].UUID != "finished-1" {
		t.Errorf("Expected UUID 'finished-1', got '%s'", games[0].UUID)
	}
	if games[0].CreatedAt.IsZero() {
		t.Errorf("Expected non-zero CreatedAt in returned game")
	}

	// 2. Unauthorized when user context is empty
	unauthReq := httptest.NewRequest(http.MethodGet, "/game/finished", nil)
	rec := httptest.NewRecorder()
	handler.GetFinishedGames(rec, unauthReq)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("Expected 401 Unauthorized for empty context user, got %d", rec.Code)
	}

}

func TestLeaderBoardModelMapping(t *testing.T) {
	domainLB := &domain.LeaderBoard{
		PlayerUUID:  "p1-uuid",
		PlayerLogin: "alice",
		WinRate:     0.85,
	}
	var webLB LeaderBoardModel
	webLB.DomainToWeb(domainLB)

	if webLB.PlayerUUID != domainLB.PlayerUUID || webLB.PlayerLogin != domainLB.PlayerLogin || webLB.WinRate != domainLB.WinRate {
		t.Errorf("DomainToWeb failed: got %+v, want %+v", webLB, domainLB)
	}
}

func TestGetLeaderboardHandler(t *testing.T) {
	repo := &MockRepo{
		Leaderboard: []domain.LeaderBoard{
			{PlayerUUID: "u1", PlayerLogin: "player1", WinRate: 0.95},
			{PlayerUUID: "u2", PlayerLogin: "player2", WinRate: 0.60},
			{PlayerUUID: "u3", PlayerLogin: "player3", WinRate: 0.33},
		},
	}
	svc := domain.NewGameService(repo, domain.Cross, domain.Nought)
	handler := NewGameHandler(svc)
	auth := &MockAuthenticator{}

	mux := http.NewServeMux()
	mux.Handle("GET /leaderboard", auth.Middleware(http.HandlerFunc(handler.GetLeaderboard)))
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 1. Default limit 50
	t.Run("default limit", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/leaderboard")
		if err != nil {
			t.Fatalf("Request failed: %v", err)
		}
		defer func() {
			_ = resp.Body.Close()
		}()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("Expected 200 OK, got %d", resp.StatusCode)
		}
		if repo.LastLeaderboardLimit != 50 {
			t.Errorf("Expected limit 50, got %d", repo.LastLeaderboardLimit)
		}

		var items []LeaderBoardModel
		if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
			t.Fatalf("Failed to decode response: %v", err)
		}
		if len(items) != 3 {
			t.Fatalf("Expected 3 items, got %d", len(items))
		}
		if items[0].PlayerUUID != "u1" || items[0].PlayerLogin != "player1" || items[0].WinRate != 0.95 {
			t.Errorf("Unexpected first item: %+v", items[0])
		}
	})

	// 2. Custom limit with ?limit=
	t.Run("limit parameter", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/leaderboard?limit=2")
		if err != nil {
			t.Fatalf("Request failed: %v", err)
		}
		defer func() {
			_ = resp.Body.Close()
		}()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("Expected 200 OK, got %d", resp.StatusCode)
		}
		if repo.LastLeaderboardLimit != 2 {
			t.Errorf("Expected limit 2, got %d", repo.LastLeaderboardLimit)
		}

		var items []LeaderBoardModel
		if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
			t.Fatalf("Failed to decode response: %v", err)
		}
		if len(items) != 2 {
			t.Fatalf("Expected 2 items, got %d", len(items))
		}
	})

	// 3. Fallback parameter ?n=
	t.Run("n parameter fallback", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/leaderboard?n=1")
		if err != nil {
			t.Fatalf("Request failed: %v", err)
		}
		defer func() {
			_ = resp.Body.Close()
		}()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("Expected 200 OK, got %d", resp.StatusCode)
		}
		if repo.LastLeaderboardLimit != 1 {
			t.Errorf("Expected limit 1, got %d", repo.LastLeaderboardLimit)
		}
	})

	// 4. Fallback parameter ?N=
	t.Run("N parameter fallback", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/leaderboard?N=1")
		if err != nil {
			t.Fatalf("Request failed: %v", err)
		}
		defer func() {
			_ = resp.Body.Close()
		}()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("Expected 200 OK, got %d", resp.StatusCode)
		}
		if repo.LastLeaderboardLimit != 1 {
			t.Errorf("Expected limit 1, got %d", repo.LastLeaderboardLimit)
		}
	})

	// 5. Invalid query parameter format = 400 Bad Request
	t.Run("invalid query parameter string", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/leaderboard?limit=abc")
		if err != nil {
			t.Fatalf("Request failed: %v", err)
		}
		defer func() {
			_ = resp.Body.Close()
		}()

		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("Expected 400 Bad Request, got %d", resp.StatusCode)
		}
	})

	// 6. Negative limit = 400 Bad Request
	t.Run("negative limit parameter", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/leaderboard?limit=-1")
		if err != nil {
			t.Fatalf("Request failed: %v", err)
		}
		defer func() {
			_ = resp.Body.Close()
		}()

		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("Expected 400 Bad Request, got %d", resp.StatusCode)
		}
	})

	// 7. Empty leaderboard returns 200 OK with empty slice []
	t.Run("empty leaderboard", func(t *testing.T) {
		emptyRepo := &MockRepo{Leaderboard: []domain.LeaderBoard{}}
		emptySvc := domain.NewGameService(emptyRepo, domain.Cross, domain.Nought)
		emptyHandler := NewGameHandler(emptySvc)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/leaderboard", nil)
		emptyHandler.GetLeaderboard(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("Expected 200 OK, got %d", rec.Code)
		}
		body := rec.Body.String()
		if body != "[]\n" {
			t.Errorf("Expected empty JSON array '[]\\n', got %q", body)
		}
	})

	// 8. Service internal error = 500
	t.Run("service internal error", func(t *testing.T) {
		errRepo := &MockRepo{LeaderboardErr: errors.New("db error")}
		errSvc := domain.NewGameService(errRepo, domain.Cross, domain.Nought)
		errHandler := NewGameHandler(errSvc)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/leaderboard", nil)
		errHandler.GetLeaderboard(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("Expected 500 Internal Server Error, got %d", rec.Code)
		}
	})
}
