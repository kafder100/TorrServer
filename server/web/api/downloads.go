package api

import (
	"net/http"

	"server/torr"

	"github.com/gin-gonic/gin"
)

type downloadReqJS struct {
	requestI
	Hash  string `json:"hash,omitempty"`
	Index int    `json:"index,omitempty"`
}

func downloads(c *gin.Context) {
	var req downloadReqJS
	if err := c.ShouldBindJSON(&req); err != nil {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	switch req.Action {
	case "start":
		if req.Hash == "" {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "hash is empty"})
			return
		}
		st, err := torr.StartDownload(req.Hash, req.Index)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, st)
	case "stop":
		if req.Hash == "" {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "hash is empty"})
			return
		}
		if req.Index <= 0 {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "index is required"})
			return
		}
		st, err := torr.StopDownloadFile(req.Hash, req.Index)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, st)
	case "cancel":
		if req.Hash == "" {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "hash is empty"})
			return
		}
		if !torr.CancelDownload(req.Hash) {
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "download not found"})
			return
		}
		c.Status(http.StatusOK)
	case "pause":
		if req.Hash == "" {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "hash is empty"})
			return
		}
		st, err := torr.PauseDownload(req.Hash)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, st)
	case "pause_file":
		if req.Hash == "" {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "hash is empty"})
			return
		}
		if req.Index <= 0 {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "index is required"})
			return
		}
		st, err := torr.PauseDownloadFile(req.Hash, req.Index)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, st)
	case "remove":
		if req.Hash == "" {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "hash is empty"})
			return
		}
		if req.Index > 0 {
			st, err := torr.RemoveDownloadFile(req.Hash, req.Index)
			if err != nil {
				c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusOK, st)
			return
		}
		if err := torr.RemoveDownload(req.Hash); err != nil {
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.Status(http.StatusOK)
	default:
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "unknown action"})
	}
}

func listDownloads(c *gin.Context) {
	c.JSON(http.StatusOK, torr.ListDownloads())
}

func getDownload(c *gin.Context) {
	st, ok := torr.GetDownloadStatus(c.Param("hash"))
	if !ok {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "download not found"})
		return
	}
	c.JSON(http.StatusOK, st)
}
