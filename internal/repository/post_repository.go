package repository

import (
	"sync"

	"github.com/yerakairzhan/blog-api-grpc/internal/repository/database/models"
)

type PostRepository struct {
	BaseRepository[models.Post, *models.Post]
}

var (
	postRepositoryInstance *PostRepository
	postRepositoryOnce     sync.Once
)

func NewPostRepository() *PostRepository {
	postRepositoryOnce.Do(func() {
		postRepositoryInstance = &PostRepository{newBaseRepository[models.Post, *models.Post]()}
	})
	return postRepositoryInstance
}
