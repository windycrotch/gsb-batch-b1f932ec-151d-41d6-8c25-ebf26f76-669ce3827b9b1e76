package main

import (
	"context"

	"Post_Analyzer_Webserver/internal/models"
	"Post_Analyzer_Webserver/internal/service"
)

// analysisAdapter lets the in-process jobs.Runner drive
// PostService.AnalyzeCharacterFrequency through the jobs.AnalysisRunner
// interface without coupling the jobs package to the service package
// (imports only flow service -> jobs in tests, never jobs -> service).
type analysisAdapter struct {
	svc *service.PostService
}

func (a *analysisAdapter) RunAnalysis(ctx context.Context) (*models.AnalyticsResult, error) {
	return a.svc.AnalyzeCharacterFrequency(ctx)
}
