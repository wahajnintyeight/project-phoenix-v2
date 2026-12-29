package controllers

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"project-phoenix/v2/internal/cache"
	"project-phoenix/v2/internal/db"
	"project-phoenix/v2/internal/enum"
	"project-phoenix/v2/internal/model"
	"project-phoenix/v2/internal/signin"
	"project-phoenix/v2/pkg/helper"
	"strings"
	"sync"
	"time"

	firebase "firebase.google.com/go"
	"github.com/golang-jwt/jwt/v4"
	"github.com/joho/godotenv"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/api/option"
)

type UserController struct {
	CollectionName string
	DB             db.DBInterface
	// One at a time, so two requests cannot both find an address free.
	registering sync.Mutex
}

func (u *UserController) GetCollectionName() string {
	return "users"
}

func (u *UserController) Register(w http.ResponseWriter, r *http.Request) (int, string, interface{}, error) {
	userModel := model.User{}
	registerModel := model.RegisterModel{}
	decodeErr := json.NewDecoder(r.Body).Decode(&registerModel)
	if decodeErr == nil {
		registerModel.Email = strings.TrimSpace(registerModel.Email)
		if !allowSignIn("register:"+proxiedIP(r), 10) {
			return int(enum.TOO_MANY_ATTEMPTS), "", nil, nil
		}
		if !validEmail(registerModel.Email) {
			return int(enum.INVALID_EMAIL), "", nil, nil
		}
		if len(registerModel.Password) < leastPassword || len(registerModel.Password) > mostPassword {
			return int(enum.INVALID_PASSWORD), "", nil, nil
		}
		if registerModel.Password != registerModel.ConfirmPassword {
			// response.SendResponse(w, http.StatusBadRequest, "Passwords do not match")
			return int(enum.PASSWORD_MISMATCH), "", nil, nil
		}
		//now let's hash the password, but first let's check if the user exists
		userQuery := map[string]interface{}{
			"email": registerModel.Email,
		}
		u.registering.Lock()
		defer u.registering.Unlock()
		user, findErr := u.DB.FindOne(userQuery, u.GetCollectionName())
		if findErr != nil && !errors.Is(findErr, mongo.ErrNoDocuments) {
			return int(enum.REGISTER_FAILED), "", nil, findErr
		}
		if user == nil {
			hashedPassword, hashErr := hashPassword(registerModel.Password)
			if hashErr != nil {
				log.Println("Error while hashing password", hashErr)
				return int(enum.ERROR), "Error while hashing password", nil, hashErr
			} else {
				//save user
				userModel = registerModel.User
				// The database names the account, not the caller.
				userModel.ID = ""
				userModel.CreatedAt = time.Now()
				userModel.UpdatedAt = time.Now()
				userModel.Password = hashedPassword

				insertedUser, userErr := u.DB.Create(userModel, u.GetCollectionName())
				if userErr != nil {
					log.Println("Error while creating user", userErr)
					return int(enum.REGISTER_FAILED), "", nil, userErr
				}
				userModel.ID = helper.InterfaceToString(insertedUser["_id"])
				userModel.Password = ""
				return int(enum.REGISTERED_SUCCESS), "", userModel, nil
			}
		} else {
			log.Println("User exists")
			// response.SendResponse(w, http.StatusBadRequest, "User already exists")
			return int(enum.EMAIL_EXISTS), "", nil, nil
		}

	} else {
		log.Println("Unable to decode request body", decodeErr)
		return -1, "Unable to decode request body", nil, decodeErr

	}
}

func (u *UserController) Login(w http.ResponseWriter, r *http.Request) (int, string, interface{}, error) {
	loginModel := model.LoginModel{}
	userModel := model.User{}
	decodeErr := json.NewDecoder(r.Body).Decode(&loginModel)
	if decodeErr == nil {
		loginModel.Email = strings.TrimSpace(loginModel.Email)
		if !allowSignIn("login:"+strings.ToLower(loginModel.Email), 10) || !allowSignIn("login:"+proxiedIP(r), 60) {
			return int(enum.TOO_MANY_ATTEMPTS), "", nil, nil
		}
		userQuery := map[string]interface{}{
			"email": loginModel.Email,
		}
		existingUser, _ := u.DB.FindOne(userQuery, u.GetCollectionName())
		if existingUser == nil {
			return int(enum.USER_NOT_FOUND), "", nil, nil
		} else {
			e := helper.MapToStruct(existingUser, &userModel)
			if e != nil {
				log.Println("Error while converting map to struct", e)
				return int(enum.ERROR), "Error while converting map to struct", nil, e
			} else {
				if u.MatchPasswords(loginModel.Password, userModel.Password) {
					generatedToken, generateEr := GenerateJWT("")
					if generateEr != nil {
						log.Println("Error while generating JWT", generateEr)
						return int(enum.ERROR), "Error while generating JWT", nil, generateEr
					} else {
						u.HandleLoginActivity(userModel, loginModel, r, generatedToken)
						result := map[string]interface{}{"token": generatedToken}
						if enum.ParseProjectType(r.Header.Get("project-type")) == signin.Project {
							if _, err := u.DB.Create(signin.Record(generatedToken, userModel.ID, time.Now()), signin.Collection); err != nil {
								return int(enum.ERROR), "", nil, err
							}
							result["id"] = userModel.ID
						}

						//hide important info
						userModel.Password = ""
						userModel.ID = ""
						result["user"] = userModel
						return int(enum.USER_LOGGED_IN), "", result, nil
					}

				} else {
					return int(enum.LOGIN_FAILED), "", nil, nil
				}
			}
		}
	} else {
		log.Println("Unable to decode request body", decodeErr)
		return int(enum.ERROR), "Unable to decode request body", nil, decodeErr

	}
}

func (u *UserController) Logout(w http.ResponseWriter, r *http.Request) (int, string, interface{}, error) {
	// userModel := model.User{}
	//body will be empty
	sessionId := r.Header.Get("sessionId")
	userName, hash, ok := r.BasicAuth()
	if !ok {
		return int(enum.USER_NOT_FOUND), "", nil, nil
	} else if userName == "" || hash == "" {

	}
	userQuery := map[string]interface{}{
		"token":     hash,
		"sessionId": sessionId,
	}
	_, er := u.DB.Delete(userQuery, "loginactivities")
	if er != nil {
		log.Println("Error while logging out", er)
		return int(enum.ERROR), "Error while logging out", nil, er
	} else {
		return int(enum.USER_LOGGED_OUT), "", nil, nil
	}
}

func (u *UserController) GoogleLogin(w http.ResponseWriter, r *http.Request) (int, string, interface{}, error) {
	// userModel := model.User{}
	//body will be empty
	log.Println("Google Login", r.Body)
	googleLoginBody := model.GoogleLoginModel{}
	decodeErr := json.NewDecoder(r.Body).Decode(&googleLoginBody)

	if decodeErr == nil {
		godotenv.Load()
		firebaseConfigPath := os.Getenv("FIREBASE_AUTH_KEY_PATH")
		log.Println("Firebase Config Path", firebaseConfigPath)
		opt := option.WithCredentialsFile(firebaseConfigPath)
		app, err := firebase.NewApp(r.Context(), nil, opt)
		if err != nil {
			log.Println("Error initializing app", err)
			return int(enum.ERROR), "Error initializing app", nil, err
		}
		client, firebaseAuthErr := app.Auth(r.Context())
		if firebaseAuthErr != nil {
			log.Println("Error initializing app", firebaseAuthErr)
			return int(enum.ERROR), "Error initializing app", nil, firebaseAuthErr
		}
		verifiedUser, verifyErr := client.VerifyIDToken(r.Context(), googleLoginBody.Token)
		if verifyErr != nil {
			log.Println("Error verifying token", verifyErr)
			return int(enum.ERROR), "Error verifying token", nil, verifyErr
		}
		googleUserModel := model.GoogleUserModel{}
		decErr := helper.MapToStruct(verifiedUser.Claims, &googleUserModel)
		if decErr != nil {
			log.Println("Error while decoding google user", decErr)
			return int(enum.ERROR), "Error while decoding google user", nil, decErr
		}
		googleUserModel.Iss = verifiedUser.Issuer
		googleUserModel.Aud = verifiedUser.Audience
		a := helper.MapToStruct(verifiedUser.Firebase.Identities, &googleUserModel.Firebase.Identities)
		if a != nil {
			log.Println("Error while decoding google user", a)
			return int(enum.ERROR), "Error while decoding google user", nil, a
		}
		// googleUserModel.Firebase.Identities.Email[0] = googleUserModel.Firebase.Identities.Email[0]
		generatedToken, generateEr := GenerateJWT(googleUserModel.Iss)
		if generateEr != nil {
			log.Println("Error while generating JWT", generateEr)
			return int(enum.ERROR), "Error while generating JWT", nil, generateEr
		} else {
			userModel := model.User{
				Email:     googleUserModel.Firebase.Identities.Email[0],
				Name:      googleUserModel.Name,
				Avatar:    googleUserModel.Picture,
				UpdatedAt: time.Now(),
			}

			returnedUserID := u.DB.UpdateOrCreate(map[string]interface{}{"email": googleUserModel.
				Firebase.Identities.Email[0]}, userModel, "users")
			if returnedUserID == nil {
				log.Println("Error while creating user", returnedUserID)
				return int(enum.ERROR), "Error while creating user", nil, nil
			} else {
				userModel.ID = helper.InterfaceToString(returnedUserID)
				u.HandleLoginActivity(userModel, model.LoginModel{FcmKey: googleLoginBody.FcmToken}, r, generatedToken)

				return int(enum.USER_LOGGED_IN), "", helper.MergeStructAndMap(userModel, map[string]interface{}{"token": generatedToken}), nil
			}
			// return int(enum.DATA_FETCHED), "", generatedToken, nil
		}
	} else {
		log.Println("Unable to decode request body", decodeErr)
		return int(enum.ERROR), "Unable to decode request body", nil, decodeErr
	}
}

func (u *UserController) HandleLoginActivity(userModel model.User, loginModel model.LoginModel, r *http.Request, token string) {
	// Construct the query to check for existing loginActivity with the same sessionId and userId
	sessionId := r.Header.Get("sessionId")
	query := bson.M{
		"sessionId": sessionId,
		"userId":    userModel.ID,
	}

	// Prepare the update or insert data
	update := bson.M{
		"userId":      userModel.ID,
		"ip":          r.RemoteAddr,
		"createdAt":   time.Now(),
		"fcmKey":      loginModel.FcmKey,
		"isRider":     false,
		"isSpectator": false,
		"deviceName":  "",
		"token":       token,
		"email":       userModel.Email,
		"updatedAt":   time.Now(),
	}

	// Call UpdateOrCreate with the constructed query and update data
	// res := u.DB.UpdateOrCreate(query, update, "loginactivities")
	controller := GetControllerInstance(enum.LoginActivityController, enum.MONGODB)
	loginActivityController := controller.(*LoginActivityController)
	res := loginActivityController.DB.UpdateOrCreate(query, update, loginActivityController.GetCollectionName())
	log.Println("Login Activity", res)

	redisLoginActivityKey := "login-activity:" + sessionId + ":" + userModel.Email
	hours := 2
	_, e := cache.GetInstance().SetWithExpiry(redisLoginActivityKey, update, hours)
	if e != nil {
		log.Println("Error while setting login activity in redis", e)
	}
}

func GenerateJWT(issuer string) (string, error) {
	expirationTime := time.Now().Add(24 * time.Hour)
	appName := ""
	if issuer != "" {
		godotenv.Load()
		appName = os.Getenv("APP_NAME")
	} else {
		appName = issuer
	}
	jwtKey := os.Getenv("JWT_KEY")
	// Without this, two logins in the same second would share a token.
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return "", err
	}
	claims := jwt.RegisteredClaims{
		ID:        hex.EncodeToString(id),
		ExpiresAt: jwt.NewNumericDate(expirationTime),
		Issuer:    appName,
		IssuedAt:  jwt.NewNumericDate(time.Now()),
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tokenString, err := token.SignedString([]byte(jwtKey))

	if err != nil {
		return "", err
	}
	return tokenString, nil
}

func (u *UserController) MatchPasswords(password string, hashedPassword string) bool {
	err := bcrypt.CompareHashAndPassword([]byte(hashedPassword), []byte(password))
	if err != nil {
		log.Println("Error while comparing passwords", err)
		return false
	}
	return true
}
func hashPassword(password string) (string, error) {
	// Each step up doubles the wait. 12 is still well above the usual minimum of 10.
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(password), 12)
	if err != nil {
		log.Println("Error while hashing password", err)
		return "", err
	}
	return string(hashedPassword), nil
}

func (u *UserController) DoesSessionIDExist(sessionID string) (interface{}, error) {
	sessionQuery := map[string]interface{}{
		"sessionID": sessionID,
	}
	sessionData, err := u.DB.FindOne(sessionQuery, u.GetCollectionName())
	log.Println("Session Data", sessionData, err)
	if err != nil {
		log.Println("Error fetching session from DB", err)
		return false, err
	} else {
		if sessionData != nil {
			return sessionData, nil
		} else {
			return false, nil
		}
	}
}

func (u *UserController) generateSessionID(length int) (string, error) {
	bytes := make([]byte, length)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}
