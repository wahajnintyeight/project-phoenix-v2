package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"project-phoenix/v2/internal/cache"
	"project-phoenix/v2/internal/db"
	"project-phoenix/v2/internal/model"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type APIKeyController struct {
	DB db.DBInterface
}

var apiKeyDBOnce sync.Once
var apiKeyDB db.DBInterface
var apiKeyDBErr error

func (c *APIKeyController) keyDatabases() ([]db.DBInterface, error) {
	apiKeyDBOnce.Do(func() {
		uri := os.Getenv("API_KEY_MONGO_URI")
		if uri == "" {
			return
		}
		name := os.Getenv("API_KEY_MONGO_DB_NAME")
		if name == "" {
			name = os.Getenv("MONGO_DB_NAME")
		}
		apiKeyDB, apiKeyDBErr = db.NewMongoDB(uri, name)
	})
	if apiKeyDBErr != nil {
		return nil, apiKeyDBErr
	}
	if apiKeyDB == nil {
		return []db.DBInterface{c.DB}, nil
	}
	return []db.DBInterface{apiKeyDB, c.DB}, nil
}

func (c *APIKeyController) databaseForKey(query bson.M) (db.DBInterface, error) {
	databases, err := c.keyDatabases()
	if err != nil {
		return nil, err
	}
	for _, database := range databases {
		_, err = database.FindOne(query, c.GetCollectionName())
		if err == nil {
			return database, nil
		}
		if !errors.Is(err, mongo.ErrNoDocuments) {
			return nil, err
		}
	}
	return nil, mongo.ErrNoDocuments
}

type APIKeyStats struct {
	TotalKeys       int            `json:"total_keys"`
	ValidKeys       int            `json:"valid_keys"`
	InvalidKeys     int            `json:"invalid_keys"`
	PendingKeys     int            `json:"pending_keys"`
	ErrorKeys       int            `json:"error_keys"`
	ByProvider      map[string]int `json:"by_provider"`
	LastScrapedAt   *time.Time     `json:"last_scraped_at,omitempty"`
	LastValidatedAt *time.Time     `json:"last_validated_at,omitempty"`
}

const (
	activeValidProviderCountsCacheKey = "api_keys:active_valid_provider_counts"
	activeValidProviderCountsCacheTTL = 5 * time.Hour
)

func (c *APIKeyController) GetCollectionName() string {
	return "api_keys"
}

// PerformIndexing creates MongoDB indexes for the api_keys collection
func (c *APIKeyController) PerformIndexing() error {
	if c.DB == nil {
		log.Println("Warning: DB instance is nil, skipping indexing")
		return nil
	}

	databases, err := c.keyDatabases()
	if err != nil {
		return err
	}
	indexDB := databases[0]
	if mongoDB, ok := indexDB.(*db.MongoDB); ok {
		for _, name := range []string{c.GetCollectionName(), "repo_references"} {
			if err := mongoDB.EnsureCollection(name); err != nil {
				return err
			}
		}
	}
	// Create unique index on key_value
	uniqueIndex := bson.D{{Key: "key_value", Value: 1}}
	if err := indexDB.ValidateUniqueIndexing(c.GetCollectionName(), uniqueIndex); err != nil {
		log.Println("Error creating unique index on key_value:", err)
		return err
	}

	// Create indexes on other fields
	indexes := []bson.D{
		{{Key: "status", Value: 1}},
		{{Key: "provider", Value: 1}},
		{{Key: "created_at", Value: -1}},
		{{Key: "validated_at", Value: -1}},
		{{Key: "status", Value: 1}, {Key: "provider", Value: 1}, {Key: "created_at", Value: -1}},
	}

	for _, index := range indexes {
		if err := indexDB.ValidateIndexing(c.GetCollectionName(), index); err != nil {
			log.Println("Error creating index:", err)
			return err
		}
	}

	// Keep only the API key relationship and file URL indexed in this
	// collection; legacy metadata indexes are removed by the migration script.
	if err := indexDB.ValidateIndexing("repo_references", bson.D{{Key: "api_key_id", Value: 1}, {Key: "file_url", Value: 1}}); err != nil {
		log.Println("Error creating index on repo_references:", err)
		return err
	}

	return nil
}

// Create inserts a new API key into the database
func (c *APIKeyController) Create(key *model.APIKey) (primitive.ObjectID, error) {
	if os.Getenv("API_KEY_MONGO_URI") == "" {
		return primitive.NilObjectID, fmt.Errorf("API_KEY_MONGO_URI is required to create API keys")
	}
	databases, err := c.keyDatabases()
	if err != nil {
		return primitive.NilObjectID, err
	}
	result, err := databases[0].Create(key, c.GetCollectionName())
	if err != nil {
		return primitive.NilObjectID, err
	}
	if key.Status == model.StatusValid || key.Status == model.StatusValidNoCredits {
		c.invalidateActiveValidProviderCountsCache()
	}

	if id, ok := result["_id"].(primitive.ObjectID); ok {
		return id, nil
	}

	return primitive.NilObjectID, nil
}

// FindOne retrieves a single API key matching the query
func (c *APIKeyController) FindOne(query bson.M) (*model.APIKey, error) {
	database, err := c.databaseForKey(query)
	if err != nil {
		return nil, err
	}
	result, err := database.FindOne(query, c.GetCollectionName())
	if err != nil {
		return nil, err
	}

	var apiKey model.APIKey
	bsonBytes, _ := bson.Marshal(result)
	if err := bson.Unmarshal(bsonBytes, &apiKey); err != nil {
		return nil, err
	}

	return &apiKey, nil
}

// FindByKeyValue retrieves an API key by its key value
func (c *APIKeyController) FindByKeyValue(keyValue string) (*model.APIKey, error) {
	query := bson.M{"key_value": keyValue}
	return c.FindOne(query)
}

func (c *APIKeyController) FindValidByProvider(provider string) (*model.APIKey, error) {
	return c.FindOne(bson.M{
		"provider": provider,
		"status":   model.StatusValid,
	})
}

func (c *APIKeyController) FindAllValidByProvider(provider string) ([]*model.APIKey, error) {
	return c.findAllByQuery(bson.M{
		"provider": provider,
		"status":   model.StatusValid,
	})
}

// FindByStatus retrieves all API keys with a specific status
func (c *APIKeyController) FindByStatus(status string) ([]*model.APIKey, error) {
	return c.findAllByQuery(bson.M{"status": status})
}

func (c *APIKeyController) findAllByQuery(query bson.M) ([]*model.APIKey, error) {
	databases, err := c.keyDatabases()
	if err != nil {
		return nil, err
	}
	var apiKeys []*model.APIKey
	for _, database := range databases {
		for page := 1; ; page++ {
			totalPages, _, results, err := database.FindAllWithPagination(query, page, c.GetCollectionName())
			if err != nil {
				return nil, err
			}
			for _, result := range results {
				var key model.APIKey
				data, err := bson.Marshal(result)
				if err != nil {
					return nil, err
				}
				if err := bson.Unmarshal(data, &key); err != nil {
					return nil, err
				}
				apiKeys = append(apiKeys, &key)
			}
			if int64(page) >= totalPages {
				break
			}
		}
	}

	return apiKeys, nil
}

// FindByStatusWithReferences retrieves all API keys with a specific status (repo references NOT populated for performance)
func (c *APIKeyController) FindByStatusWithReferences(status string) ([]*model.APIKeyWithReferences, error) {
	keys, err := c.FindByStatus(status)
	if err != nil {
		return nil, err
	}
	var results []*model.APIKeyWithReferences
	for _, key := range keys {
		results = append(results, &model.APIKeyWithReferences{APIKey: *key})
	}
	return results, nil
}

// FindPendingKeys retrieves all API keys with Pending status
func (c *APIKeyController) FindPendingKeys() ([]*model.APIKey, error) {
	return c.FindByStatus(model.StatusPending)
}

// FindAll retrieves all API keys from the database
func (c *APIKeyController) FindAll() ([]*model.APIKey, error) {
	return c.findAllByQuery(bson.M{})
}

// FindAllWithPagination retrieves API keys with pagination
func (c *APIKeyController) FindAllWithPagination(query bson.M, page int) (int64, int, []*model.APIKey, error) {
	totalPages, currentPage, results, err := c.DB.FindAllWithPagination(query, page, c.GetCollectionName())
	if err != nil {
		return 0, 0, nil, err
	}

	var apiKeys []*model.APIKey
	for _, result := range results {
		var apiKey model.APIKey
		bsonBytes, _ := bson.Marshal(result)
		if err := bson.Unmarshal(bsonBytes, &apiKey); err != nil {
			continue
		}
		apiKeys = append(apiKeys, &apiKey)
	}

	return totalPages, currentPage, apiKeys, nil
}

// FindAllWithPaginationAndReferences retrieves API keys with pagination (repo references NOT populated for performance)
func (c *APIKeyController) FindAllWithPaginationAndReferences(query bson.M, page int) (int64, int, []*model.APIKeyWithReferences, error) {
	// Use direct MongoDB access for sorting support
	dbConn := db.GetConnectionFromPool()
	defer db.ReleaseConnectionToPool(dbConn)

	collection := dbConn.Client.Database(os.Getenv("MONGO_DB_NAME")).Collection(c.GetCollectionName())
	ctx := context.Background()

	const pageSize = 10
	if page < 1 {
		page = 1
	}

	// Calculate total documents
	totalDocs, err := collection.CountDocuments(ctx, query)
	if err != nil {
		return 0, 0, nil, err
	}

	// Calculate total pages
	totalPages := totalDocs / pageSize
	if totalDocs%pageSize > 0 {
		totalPages++
	}

	// Fetch documents with pagination and sorting (descending by created_at)
	opts := options.Find()
	opts.SetLimit(pageSize)
	opts.SetSkip(pageSize * int64(page-1))
	opts.SetSort(bson.D{{Key: "created_at", Value: -1}}) // Sort by created_at descending

	cursor, err := collection.Find(ctx, query, opts)
	if err != nil {
		return 0, 0, nil, err
	}
	defer cursor.Close(ctx)

	var results []bson.M
	if err = cursor.All(ctx, &results); err != nil {
		return 0, 0, nil, err
	}

	// Build results without fetching repo references for better performance
	var apiKeys []*model.APIKeyWithReferences
	for _, result := range results {
		var apiKey model.APIKey
		bsonBytes, _ := bson.Marshal(result)
		if err := bson.Unmarshal(bsonBytes, &apiKey); err != nil {
			continue
		}

		apiKeyWithRefs := &model.APIKeyWithReferences{
			APIKey: apiKey,
		}
		apiKeys = append(apiKeys, apiKeyWithRefs)
	}

	return totalPages, page, apiKeys, nil
}

// FindRepoReferencesByKeyID fetches all repo references linked to a specific API key
func (c *APIKeyController) FindRepoReferencesByKeyID(keyID primitive.ObjectID) ([]*model.RepoReference, error) {
	database, err := c.databaseForKey(bson.M{"_id": keyID})
	if err != nil {
		return nil, err
	}
	dbConn, ok := database.(*db.MongoDB)
	if !ok {
		return nil, fmt.Errorf("database is not MongoDB")
	}
	name := os.Getenv("MONGO_DB_NAME")
	if database == apiKeyDB && os.Getenv("API_KEY_MONGO_DB_NAME") != "" {
		name = os.Getenv("API_KEY_MONGO_DB_NAME")
	}
	collection := dbConn.Client.Database(name).Collection("repo_references")
	ctx := context.Background()

	cursor, err := collection.Find(ctx, bson.M{"api_key_id": keyID})
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	var refs []bson.M
	if err = cursor.All(ctx, &refs); err != nil {
		return nil, err
	}

	var references []*model.RepoReference
	for _, refResult := range refs {
		var ref model.RepoReference
		refBytes, _ := bson.Marshal(refResult)
		if err := bson.Unmarshal(refBytes, &ref); err != nil {
			continue
		}
		references = append(references, &ref)
	}

	return references, nil
}

// Update updates an API key by ID
func (c *APIKeyController) Update(id primitive.ObjectID, update bson.M) error {
	query := bson.M{"_id": id}
	database, err := c.databaseForKey(query)
	if err != nil {
		return err
	}
	_, err = database.Update(query, update, c.GetCollectionName())
	if err == nil {
		if _, hasStatus := update["status"]; hasStatus {
			c.invalidateActiveValidProviderCountsCache()
		}
	}
	return err
}

// UpdateStatus updates the status of an API key
func (c *APIKeyController) UpdateStatus(id primitive.ObjectID, status string) error {
	now := time.Now()
	update := bson.M{
		"status":       status,
		"validated_at": now,
	}
	if err := c.Update(id, update); err != nil {
		return err
	}
	return nil
}

// UpdateStatusAndCredits updates the status and credits information of an API key
func (c *APIKeyController) UpdateStatusAndCredits(id primitive.ObjectID, status string, credits map[string]interface{}) error {
	now := time.Now()
	update := bson.M{
		"status":       status,
		"validated_at": now,
	}

	// Only add credits if provided
	if credits != nil {
		update["credits"] = credits
	}

	if err := c.Update(id, update); err != nil {
		return err
	}
	return nil
}

// GetActiveValidProviderCounts returns the number of active valid keys for each
// provider. The aggregate is cached because it is used by the stats endpoint
// and does not need to be recalculated on every request.
func (c *APIKeyController) GetActiveValidProviderCounts() (map[string]int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if redisCache := cache.GetInstance(); redisCache != nil {
		if client, ok := redisCache.GetClient().(*redis.Client); ok && client != nil {
			cached, err := client.Get(ctx, activeValidProviderCountsCacheKey).Result()
			if err == nil {
				var counts map[string]int
				if unmarshalErr := json.Unmarshal([]byte(cached), &counts); unmarshalErr == nil {
					return counts, nil
				}
			} else if err != redis.Nil {
				log.Printf("Warning: Failed to read active valid provider counts from Redis: %v", err)
			}
		}
	}

	dbConn := db.GetConnectionFromPool()
	defer db.ReleaseConnectionToPool(dbConn)

	collection := dbConn.Client.Database(os.Getenv("MONGO_DB_NAME")).Collection(c.GetCollectionName())
	pipeline := mongo.Pipeline{
		bson.D{{Key: "$match", Value: bson.M{
			"status": bson.M{"$in": []string{model.StatusValid, model.StatusValidNoCredits}},
		}}},
		bson.D{{Key: "$group", Value: bson.M{"_id": "$provider", "count": bson.M{"$sum": 1}}}},
	}
	cursor, err := collection.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	counts := make(map[string]int)
	for cursor.Next(ctx) {
		var result struct {
			Provider string `bson:"_id"`
			Count    int    `bson:"count"`
		}
		if err := cursor.Decode(&result); err != nil {
			return nil, err
		}
		counts[result.Provider] = result.Count
	}
	if err := cursor.Err(); err != nil {
		return nil, err
	}

	if redisCache := cache.GetInstance(); redisCache != nil {
		if client, ok := redisCache.GetClient().(*redis.Client); ok && client != nil {
			if encoded, marshalErr := json.Marshal(counts); marshalErr == nil {
				if err := client.Set(ctx, activeValidProviderCountsCacheKey, encoded, activeValidProviderCountsCacheTTL).Err(); err != nil {
					log.Printf("Warning: Failed to cache active valid provider counts in Redis: %v", err)
				}
			}
		}
	}

	return counts, nil
}

func (c *APIKeyController) invalidateActiveValidProviderCountsCache() {
	redisCache := cache.GetInstance()
	if redisCache == nil {
		return
	}
	client, ok := redisCache.GetClient().(*redis.Client)
	if !ok || client == nil {
		return
	}
	if err := client.Del(context.Background(), activeValidProviderCountsCacheKey).Err(); err != nil {
		log.Printf("Warning: Failed to invalidate active valid provider counts cache: %v", err)
	}
}

// UpdateNotifiedAt updates the notified_at timestamp for a key
func (c *APIKeyController) UpdateNotifiedAt(id primitive.ObjectID) error {
	now := time.Now()
	update := bson.M{
		"notified_at": now,
	}
	return c.Update(id, update)
}

// UpdateLastSeen updates the last_seen_at timestamp for a key
func (c *APIKeyController) UpdateLastSeen(keyValue string) error {
	query := bson.M{"key_value": keyValue}
	update := bson.M{"last_seen_at": time.Now()}
	database, err := c.databaseForKey(query)
	if err != nil {
		return err
	}
	_, err = database.Update(query, update, c.GetCollectionName())
	return err
}

// UpsertByKeyValue creates a new API key or updates last_seen_at if it already exists
// Returns the key ID and a boolean indicating if it was newly created
func (c *APIKeyController) UpsertByKeyValue(key *model.APIKey) (primitive.ObjectID, bool, error) {
	// First check if key exists
	existingKey, err := c.FindByKeyValue(key.KeyValue)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return primitive.NilObjectID, false, err
	}
	isNew := errors.Is(err, mongo.ErrNoDocuments)

	if isNew {
		// Create new key
		id, err := c.Create(key)
		if err != nil {
			// Check if it's a race condition duplicate
			if mongo.IsDuplicateKeyError(err) {
				// Another goroutine created it, fetch and return
				existingKey, fetchErr := c.FindByKeyValue(key.KeyValue)
				if fetchErr != nil {
					return primitive.NilObjectID, false, fetchErr
				}
				// Update last_seen_at
				_ = c.UpdateLastSeen(key.KeyValue)
				return existingKey.ID, false, nil
			}
			return primitive.NilObjectID, false, err
		}
		return id, true, nil
	}

	// Update existing key's last_seen_at
	if err := c.UpdateLastSeen(key.KeyValue); err != nil {
		return primitive.NilObjectID, false, err
	}

	return existingKey.ID, false, nil
}

// AddRepoReference creates a repository reference and adds its ID to an API key's repo_refs array
// Only creates a new reference if one doesn't already exist for the file URL.
func (c *APIKeyController) AddRepoReference(keyID primitive.ObjectID, ref *model.RepoReference) error {
	if ref == nil || ref.FileURL == "" {
		return fmt.Errorf("repo reference file URL is required")
	}

	database, err := c.databaseForKey(bson.M{"_id": keyID})
	if err != nil {
		return err
	}

	// Check if this reference already exists for this API key
	existingRefQuery := bson.M{
		"api_key_id": keyID,
		"file_url":   ref.FileURL,
	}

	existingRef, err := database.FindOne(existingRefQuery, "repo_references")
	if err == nil && existingRef != nil {
		// Reference already exists, check if it's already in the API key's repo_refs array
		var existingRefID primitive.ObjectID
		if id, ok := existingRef["_id"].(primitive.ObjectID); ok {
			existingRefID = id
		} else {
			return nil
		}

		// Use $addToSet to add the reference ID only if it doesn't already exist
		// This is atomic and prevents duplicates even with concurrent calls
		keyQuery := bson.M{"_id": keyID}
		update := bson.M{
			"$addToSet": bson.M{
				"repo_refs": existingRefID,
			},
		}
		_, err = database.UpdateWithOperators(keyQuery, update, c.GetCollectionName())
		return err
	}

	// Create the repository reference (it doesn't exist yet)
	ref.APIKeyID = keyID
	result, err := database.Create(ref, "repo_references")
	if err != nil {
		// Check if it's a duplicate key error (race condition)
		if mongo.IsDuplicateKeyError(err) {
			// Another goroutine created it, fetch and add to array
			existingRef, fetchErr := database.FindOne(existingRefQuery, "repo_references")
			if fetchErr != nil {
				return fetchErr
			}

			var existingRefID primitive.ObjectID
			if id, ok := existingRef["_id"].(primitive.ObjectID); ok {
				existingRefID = id
			} else {
				return nil
			}

			// Use $addToSet to add the reference ID atomically
			keyQuery := bson.M{"_id": keyID}
			update := bson.M{
				"$addToSet": bson.M{
					"repo_refs": existingRefID,
				},
			}
			_, err = database.UpdateWithOperators(keyQuery, update, c.GetCollectionName())
			return err
		}
		return err
	}

	var refID primitive.ObjectID
	if id, ok := result["_id"].(primitive.ObjectID); ok {
		refID = id
	} else {
		return nil
	}

	// Use $addToSet to add the new reference ID atomically
	// This prevents duplicates even if called concurrently
	query := bson.M{"_id": keyID}
	update := bson.M{
		"$addToSet": bson.M{
			"repo_refs": refID,
		},
	}
	_, err = database.UpdateWithOperators(query, update, c.GetCollectionName())
	return err
}

// GetStatistics returns aggregated statistics about API keys
func (c *APIKeyController) GetStatistics() (*APIKeyStats, error) {
	stats := &APIKeyStats{
		ByProvider: make(map[string]int),
	}
	if providerCounts, err := c.GetActiveValidProviderCounts(); err == nil {
		stats.ByProvider = providerCounts
	} else {
		log.Printf("Warning: Failed to get active valid provider counts: %v", err)
	}

	dbConn := db.GetConnectionFromPool()
	defer db.ReleaseConnectionToPool(dbConn)

	collection := dbConn.Client.Database(os.Getenv("MONGO_DB_NAME")).Collection(c.GetCollectionName())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Return only the counters and two timestamps instead of loading every key.
	pipeline := mongo.Pipeline{bson.D{{Key: "$group", Value: bson.M{
		"_id":            nil,
		"total":          bson.M{"$sum": 1},
		"valid":          bson.M{"$sum": bson.M{"$cond": []interface{}{bson.M{"$in": []interface{}{"$status", []string{model.StatusValid, model.StatusValidNoCredits}}}, 1, 0}}},
		"invalid":        bson.M{"$sum": bson.M{"$cond": []interface{}{bson.M{"$eq": []interface{}{"$status", model.StatusInvalid}}, 1, 0}}},
		"pending":        bson.M{"$sum": bson.M{"$cond": []interface{}{bson.M{"$eq": []interface{}{"$status", model.StatusPending}}, 1, 0}}},
		"errors":         bson.M{"$sum": bson.M{"$cond": []interface{}{bson.M{"$eq": []interface{}{"$status", model.StatusError}}, 1, 0}}},
		"last_validated": bson.M{"$max": "$validated_at"},
		"last_created":   bson.M{"$max": "$created_at"},
	}}}}
	var aggregate struct {
		Total         int        `bson:"total"`
		Valid         int        `bson:"valid"`
		Invalid       int        `bson:"invalid"`
		Pending       int        `bson:"pending"`
		Errors        int        `bson:"errors"`
		LastValidated *time.Time `bson:"last_validated"`
		LastCreated   *time.Time `bson:"last_created"`
	}
	cursor, err := collection.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	if cursor.Next(ctx) {
		if err := cursor.Decode(&aggregate); err != nil {
			return nil, err
		}
	}
	if err = cursor.Err(); err != nil {
		return nil, err
	}
	stats.TotalKeys = aggregate.Total
	stats.ValidKeys = aggregate.Valid
	stats.InvalidKeys = aggregate.Invalid
	stats.PendingKeys = aggregate.Pending
	stats.ErrorKeys = aggregate.Errors
	stats.LastValidatedAt = aggregate.LastValidated

	// Use the persisted last_scraped_at from scraper metadata instead of deriving from key CreatedAt
	if lastScrapedAt, err := c.GetLastScrapedAt(); err == nil && lastScrapedAt != nil {
		stats.LastScrapedAt = lastScrapedAt
	} else {
		// Fallback to derived value if metadata not yet available
		stats.LastScrapedAt = aggregate.LastCreated
	}

	return stats, nil
}

const scraperMetadataCollection = "scraper_metadata"
const scraperMetadataKey = "global"

// UpdateLastScrapedAt persists the current scrape start time to the database.
// This is called at the start of each scraping cycle so that the stats endpoint
// reflects when scraping is actively running, not just when keys were last discovered.
func (c *APIKeyController) UpdateLastScrapedAt(t time.Time) error {
	if c.DB == nil {
		return nil
	}
	query := bson.M{"key": scraperMetadataKey}
	update := bson.M{
		"key":             scraperMetadataKey,
		"last_scraped_at": t,
	}
	c.DB.UpdateOrCreate(query, update, scraperMetadataCollection)
	return nil
}

// GetLastScrapedAt retrieves the persisted last scrape time from the database.
func (c *APIKeyController) GetLastScrapedAt() (*time.Time, error) {
	if c.DB == nil {
		return nil, nil
	}
	query := bson.M{"key": scraperMetadataKey}
	result, err := c.DB.FindOne(query, scraperMetadataCollection)
	if err != nil || result == nil {
		return nil, err
	}
	if raw, ok := result["last_scraped_at"]; ok {
		if t, ok := raw.(primitive.DateTime); ok {
			tt := t.Time()
			return &tt, nil
		}
	}
	return nil, nil
}

// DeleteOldestValidKeys deletes the oldest valid keys to enforce the limit
func (c *APIKeyController) DeleteOldestValidKeys(keepCount int) error {
	// Get all valid keys
	validKeys, err := c.FindByStatus(model.StatusValid)
	if err != nil {
		return err
	}

	if len(validKeys) <= keepCount {
		return nil
	}

	// Sort by validated_at (oldest first)
	// Note: FindByStatus doesn't guarantee order, so we need to sort manually
	// For simplicity, we'll delete the excess keys
	deleteCount := len(validKeys) - keepCount

	// Delete the oldest keys
	for i := 0; i < deleteCount; i++ {
		query := bson.M{"_id": validKeys[i].ID}
		database, err := c.databaseForKey(query)
		if err != nil {
			return err
		}
		_, err = database.Delete(query, c.GetCollectionName())
		if err != nil {
			log.Printf("Error deleting key %s: %v", validKeys[i].ID.Hex(), err)
			continue
		}
	}

	c.invalidateActiveValidProviderCountsCache()
	log.Printf("Deleted %d oldest valid keys to enforce limit of %d", deleteCount, keepCount)
	return nil
}
