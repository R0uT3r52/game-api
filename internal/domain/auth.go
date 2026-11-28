package domain

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

func getJwtSecret() ([]byte, error) {
	secret := os.Getenv("JWT_SECRET")
	if len(secret) == 0 {
		return nil, &JwtSecretError{}
	}
	return []byte(secret), nil
}

func (au *AuthService) Register(ctx context.Context, req SignUpRequest) error {
	if len(req.Login) == 0 || len(req.Password) == 0 {
		return &ValidationError{Message: "User must specify login and password"}
	}

	existingUser, err := au.UserSvc.GetUserByLogin(ctx, req.Login)
	if err != nil {
		return err
	}
	if existingUser != nil {
		return &UserAlreadyExistsError{Login: req.Login}
	}

	id := uuid.New()

	hashedPwd, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}

	err = au.UserSvc.SaveUser(ctx, User{
		UUID:         id.String(),
		Login:        req.Login,
		PasswordHash: string(hashedPwd),
	})
	return err
}

func (au *AuthService) Authorize(ctx context.Context, jwtReq *JwtRequest) (jwtRep *JwtResponse, err error) {

	user, err := au.UserSvc.GetUserByLogin(ctx, jwtReq.Login)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, &IncorrectCredsError{
			login: jwtReq.Login,
		}
	}

	err = bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(jwtReq.Password))
	if err != nil {
		return nil, &IncorrectCredsError{
			login: jwtReq.Login,
		}
	}

	accTkn, err := au.JwtProvider.GenerateAccessToken(user)
	if err != nil {
		return nil, err
	}

	refTkn, err := au.JwtProvider.GenerateRefreshToken(user)
	if err != nil {
		return nil, err
	}

	ans := JwtResponse{
		Type:         "Bearer",
		AccessToken:  accTkn,
		RefreshToken: refTkn,
	}

	return &ans, nil
}

func (au *AuthService) UpdateAccessToken(ctx context.Context, refreshToken string) (*JwtResponse, error) {
	err := au.JwtProvider.ValidateRefreshToken(refreshToken)
	if err != nil {
		return nil, err
	}

	jti, err := au.JwtProvider.GetJTIFromToken(refreshToken)
	if err != nil {
		return nil, err
	}

	blacklisted, err := au.JwtBlacklistProvider.IsBlacklisted(ctx, jti)
	if err != nil {
		return nil, err
	}

	if blacklisted {
		return nil, &InvalidTokenError{}
	}

	uuid, err := au.JwtProvider.GetUUIDFromToken(refreshToken)
	if err != nil {
		return nil, err
	}
	if len(uuid) == 0 {
		return nil, &InvalidTokenError{}
	}

	user, err := au.GetUser(ctx, uuid)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, &IncorrectCredsError{}
	}

	accTkn, err := au.JwtProvider.GenerateAccessToken(user)
	if err != nil {
		return nil, err
	}

	ans := JwtResponse{
		Type:         "Bearer",
		RefreshToken: refreshToken,
		AccessToken:  accTkn,
	}

	return &ans, nil
}

func (au *AuthService) UpdateRefreshToken(ctx context.Context, refreshToken string) (*JwtResponse, error) {
	err := au.JwtProvider.ValidateRefreshToken(refreshToken)
	if err != nil {
		return nil, err
	}

	refJTI, err := au.JwtProvider.GetJTIFromToken(refreshToken)
	if err != nil {
		return nil, err
	}

	blacklisted, err := au.JwtBlacklistProvider.IsBlacklisted(ctx, refJTI)
	if err != nil {
		return nil, err
	}

	if blacklisted {
		return nil, &InvalidTokenError{}
	}

	refExp, err := au.JwtProvider.GetEXPFromToken(refreshToken)
	if err != nil {
		return nil, err
	}

	uuid, err := au.JwtProvider.GetUUIDFromToken(refreshToken)
	if err != nil {
		return nil, err
	}
	if len(uuid) == 0 {
		return nil, &InvalidTokenError{}
	}

	user, err := au.GetUser(ctx, uuid)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, &IncorrectCredsError{}
	}

	accTkn, err := au.JwtProvider.GenerateAccessToken(user)
	if err != nil {
		return nil, err
	}
	refTkn, err := au.JwtProvider.GenerateRefreshToken(user)
	if err != nil {
		return nil, err
	}

	err = au.JwtBlacklistProvider.AddToBlacklist(ctx, refJTI, refExp)
	if err != nil {
		var e *TokenInBlacklist
		if errors.As(err, &e) {
			return nil, &InvalidTokenError{}
		}
		return nil, err
	}

	ans := JwtResponse{
		Type:         "Bearer",
		RefreshToken: refTkn,
		AccessToken:  accTkn,
	}

	return &ans, nil
}

func (au *AuthService) GetUser(ctx context.Context, uuid string) (*User, error) {
	return au.UserSvc.GetUser(ctx, uuid)
}

func NewJwtProvider() (JwtProviderInterface, error) {
	sec, err := getJwtSecret()
	if err != nil {
		return nil, err
	}
	return &JwtProvider{secret: sec}, nil
}

func (jwtp *JwtProvider) GenerateAccessToken(user *User) (string, error) {
	claims := jwt.MapClaims{
		"uuid":       user.UUID,
		"exp":        time.Now().Add(time.Hour * 24).Unix(),
		"token_type": "access",
		"jti":        uuid.NewString(),
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)

	return token.SignedString(jwtp.secret)
}

func (jwtp *JwtProvider) GenerateRefreshToken(user *User) (string, error) {
	claims := jwt.MapClaims{
		"uuid":       user.UUID,
		"exp":        time.Now().Add(24 * 7 * time.Hour).Unix(),
		"token_type": "refresh",
		"jti":        uuid.NewString(),
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)

	return token.SignedString(jwtp.secret)
}

func (jwtp *JwtProvider) parseClaims(token string) (jwt.MapClaims, error) {
	tkn, err := jwt.Parse(token, func(t *jwt.Token) (any, error) {
		if t.Method.Alg() != "HS256" {
			return nil, &InvalidTokenError{}
		}
		return jwtp.secret, nil
	})
	if err != nil || !tkn.Valid {
		return nil, &InvalidTokenError{}
	}

	claims, ok := tkn.Claims.(jwt.MapClaims)
	if !ok {
		return nil, &InvalidTokenError{}
	}

	return claims, nil
}

func (jwtp *JwtProvider) ValidateAccessToken(token string) error {
	claims, err := jwtp.parseClaims(token)
	if err != nil {
		return err
	}

	tknType, ok := claims["token_type"].(string)
	if !ok || tknType != "access" {
		return &InvalidTokenError{}
	}

	return nil
}

func (jwtp *JwtProvider) ValidateRefreshToken(token string) error {
	claims, err := jwtp.parseClaims(token)
	if err != nil {
		return err
	}

	tknType, ok := claims["token_type"].(string)
	if !ok || tknType != "refresh" {
		return &InvalidTokenError{}
	}

	return nil
}

func (jwtp *JwtProvider) GetJTIFromToken(token string) (string, error) {
	claims, err := jwtp.parseClaims(token)
	if err != nil {
		return "", err
	}

	jti, ok := claims["jti"].(string)
	if !ok || len(jti) == 0 {
		return "", &InvalidTokenError{}
	}

	return jti, nil
}

func (jwtp *JwtProvider) GetEXPFromToken(token string) (time.Time, error) {
	claims, err := jwtp.parseClaims(token)
	if err != nil {
		return time.Time{}, err
	}

	numericDate, err := claims.GetExpirationTime()
	if err != nil || numericDate == nil {
		return time.Time{}, &InvalidTokenError{}
	}

	return numericDate.Time, nil
}

func (jwtp *JwtProvider) GetUUIDFromToken(token string) (string, error) {
	claims, err := jwtp.parseClaims(token)
	if err != nil {
		return "", err
	}

	uuid, ok := claims["uuid"].(string)
	if !ok {
		return "", &InvalidTokenError{}
	}

	return uuid, nil
}
