package checker

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/go-github/v83/github"
	"github.com/k1LoW/gh-wait/internal/rule"
)

type PRChecker struct {
	client      *github.Client
	currentUser string
}

func NewPRChecker(client *github.Client, currentUser string) *PRChecker {
	return &PRChecker{client: client, currentUser: currentUser}
}

func (c *PRChecker) Check(ctx context.Context, r *rule.WatchRule) (bool, bool, error) {
	return c.CheckConditions(ctx, r, r.Conditions)
}

func (c *PRChecker) CheckConditions(ctx context.Context, r *rule.WatchRule, conditions []string) (bool, bool, error) {
	return evalConditions(ctx, r, conditions, c.checkCondition, true)
}

func (c *PRChecker) CheckState(ctx context.Context, r *rule.WatchRule, conditions []string) (bool, bool, error) {
	return evalConditions(ctx, r, conditions, c.checkCondition, false)
}

// checkCondition returns (matched, stateKey, selfFiltered, terminal, error).
// stateKey is empty for event-based conditions (commented) — they bypass transition tracking.
// stateKey is non-empty for state-based conditions — used to detect transitions.
// selfFiltered is true when a match was ignored due to user-based filtering.
// terminal is true for irreversible conditions (merged, closed) that bypass seeding.
func (c *PRChecker) checkCondition(ctx context.Context, owner, repo string, r *rule.WatchRule, cond string, skipUserFilter bool) (bool, string, bool, bool, error) {
	switch cond {
	case "approved":
		matched, selfFiltered, err := c.checkApproved(ctx, owner, repo, r, skipUserFilter)
		return matched, "true", selfFiltered, false, err
	case "merged":
		matched, selfFiltered, err := c.checkMerged(ctx, owner, repo, r, skipUserFilter)
		return matched, "true", selfFiltered, true, err
	case "closed":
		matched, selfFiltered, err := checkClosed(ctx, c.client, c.currentUser, r.CompiledIgnoreUsers(), owner, repo, r.Number, skipUserFilter)
		return matched, "true", selfFiltered, true, err
	case "ci-completed", "ci-finished":
		matched, stateKey, err := c.checkCIFinished(ctx, owner, repo, r.Number)
		return matched, stateKey, false, false, err
	case "ci-failed":
		matched, stateKey, err := c.checkCIFailed(ctx, owner, repo, r.Number)
		return matched, stateKey, false, false, err
	case "commented":
		matched, selfFiltered, err := c.checkCommented(ctx, owner, repo, r, skipUserFilter)
		return matched, "", selfFiltered, false, err
	}
	return false, "", false, false, nil
}

func (c *PRChecker) checkApproved(ctx context.Context, owner, repo string, r *rule.WatchRule, skipUserFilter bool) (matched bool, selfFiltered bool, err error) {
	opts := &github.ListOptions{PerPage: 100}
	anySelfFiltered := false
	for {
		reviews, resp, err := c.client.PullRequests.ListReviews(ctx, owner, repo, r.Number, opts)
		if err != nil {
			return false, false, skipNotFound(err)
		}
		for _, review := range reviews {
			if review.GetState() == "APPROVED" {
				if !skipUserFilter && shouldIgnoreUser(c.currentUser, r.CompiledIgnoreUsers(), review.GetUser().GetLogin()) {
					anySelfFiltered = true
					continue
				}
				return true, false, nil
			}
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	if anySelfFiltered {
		return true, true, nil
	}
	return false, false, nil
}

func (c *PRChecker) checkMerged(ctx context.Context, owner, repo string, r *rule.WatchRule, skipUserFilter bool) (matched bool, selfFiltered bool, err error) {
	pr, _, err := c.client.PullRequests.Get(ctx, owner, repo, r.Number)
	if err != nil {
		return false, false, skipNotFound(err)
	}
	if !pr.GetMerged() {
		return false, false, nil
	}
	if !skipUserFilter && shouldIgnoreUser(c.currentUser, r.CompiledIgnoreUsers(), pr.GetMergedBy().GetLogin()) {
		return true, true, nil
	}
	return true, false, nil
}

// checkCIFinished returns (matched, sha, error). SHA is the stateKey for CI conditions.
func (c *PRChecker) checkCIFinished(ctx context.Context, owner, repo string, number int) (bool, string, error) {
	pr, _, err := c.client.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return false, "", skipNotFound(err)
	}
	sha := pr.GetHead().GetSHA()
	if sha == "" {
		return false, "", nil
	}

	statusOpts := &github.ListOptions{PerPage: 100}
	hasStatuses := false
	for {
		combined, resp, err := c.client.Repositories.GetCombinedStatus(ctx, owner, repo, sha, statusOpts)
		if err != nil {
			return false, sha, skipNotFound(err)
		}
		// The combined state is failure if any context fails, even when other
		// contexts are still pending. Inspect every page of individual statuses.
		// No statuses produces a combined state of pending by default.
		if len(combined.Statuses) > 0 {
			hasStatuses = true
			if combined.GetState() == "pending" {
				return false, sha, nil
			}
		}
		for _, status := range combined.Statuses {
			if status.GetState() == "pending" {
				return false, sha, nil
			}
		}
		if resp.NextPage == 0 {
			break
		}
		statusOpts.Page = resp.NextPage
	}

	opts := &github.ListCheckRunsOptions{PerPage: 100}
	for {
		checkRuns, resp, err := c.client.Checks.ListCheckRunsForRef(ctx, owner, repo, sha, opts)
		if err != nil {
			return false, sha, skipNotFound(err)
		}
		for _, cr := range checkRuns.CheckRuns {
			if cr.GetStatus() != "completed" {
				return false, sha, nil
			}
		}
		// Require at least one status or check run to be present
		if opts.Page == 0 && !hasStatuses && checkRuns.GetTotal() == 0 {
			return false, sha, nil
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return true, sha, nil
}

// checkCIFailed returns (matched, sha, error). SHA is the stateKey for CI conditions.
func (c *PRChecker) checkCIFailed(ctx context.Context, owner, repo string, number int) (bool, string, error) {
	pr, _, err := c.client.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return false, "", skipNotFound(err)
	}
	sha := pr.GetHead().GetSHA()
	if sha == "" {
		return false, "", nil
	}

	combined, _, err := c.client.Repositories.GetCombinedStatus(ctx, owner, repo, sha, nil)
	if err != nil {
		return false, sha, skipNotFound(err)
	}
	for _, s := range combined.Statuses {
		if s.GetState() == "failure" {
			return true, sha, nil
		}
	}

	opts := &github.ListCheckRunsOptions{PerPage: 100}
	for {
		checkRuns, resp, err := c.client.Checks.ListCheckRunsForRef(ctx, owner, repo, sha, opts)
		if err != nil {
			return false, sha, skipNotFound(err)
		}
		for _, cr := range checkRuns.CheckRuns {
			if cr.GetConclusion() == "failure" {
				return true, sha, nil
			}
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return false, sha, nil
}

func (c *PRChecker) checkCommented(ctx context.Context, owner, repo string, r *rule.WatchRule, skipUserFilter bool) (matched bool, selfFiltered bool, err error) {
	since := r.SinceTime()

	issueMatched, issueSelfFiltered, err := checkIssueCommented(ctx, c.client, c.currentUser, r.CompiledIgnoreUsers(), owner, repo, r.Number, since, skipUserFilter)
	if err != nil {
		return false, false, err
	}
	if issueMatched && !issueSelfFiltered {
		return true, false, nil
	}

	anySelfFiltered := issueSelfFiltered

	reviewOpts := &github.PullRequestListCommentsOptions{
		Since:   since,
		PerPage: 100,
	}
	for {
		reviewComments, resp, err := c.client.PullRequests.ListComments(ctx, owner, repo, r.Number, reviewOpts)
		if err != nil {
			return false, false, skipNotFound(err)
		}
		for _, comment := range reviewComments {
			if !skipUserFilter && shouldIgnoreUser(c.currentUser, r.CompiledIgnoreUsers(), comment.GetUser().GetLogin()) {
				anySelfFiltered = true
				continue
			}
			return true, false, nil
		}
		if resp.NextPage == 0 {
			break
		}
		reviewOpts.Page = resp.NextPage
	}

	listOpts := &github.ListOptions{PerPage: 100}
	for {
		reviews, resp, err := c.client.PullRequests.ListReviews(ctx, owner, repo, r.Number, listOpts)
		if err != nil {
			return false, false, skipNotFound(err)
		}
		for _, review := range reviews {
			if review.GetSubmittedAt().After(since) && review.GetBody() != "" {
				if !skipUserFilter && shouldIgnoreUser(c.currentUser, r.CompiledIgnoreUsers(), review.GetUser().GetLogin()) {
					anySelfFiltered = true
					continue
				}
				return true, false, nil
			}
		}
		if resp.NextPage == 0 {
			break
		}
		listOpts.Page = resp.NextPage
	}
	if anySelfFiltered {
		return true, true, nil
	}
	return false, false, nil
}

func skipNotFound(err error) error {
	var errResp *github.ErrorResponse
	if errors.As(err, &errResp) && errResp.Response.StatusCode == http.StatusNotFound {
		return nil
	}
	// GraphQL "NOT_FOUND" or "Could not resolve" errors from shurcooL/githubv4
	if isGraphQLNotFound(err) {
		return nil
	}
	return err
}

func isGraphQLNotFound(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Could not resolve") || strings.Contains(msg, "NOT_FOUND")
}
