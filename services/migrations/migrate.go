// Copyright 2019 The Gitea Authors. All rights reserved.
// Copyright 2018 Jonas Franz. All rights reserved.
// SPDX-License-Identifier: MIT

package migrations

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	repo_model "gitea.dev/models/repo"
	system_model "gitea.dev/models/system"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/container"
	"gitea.dev/modules/egress"
	"gitea.dev/modules/git"
	"gitea.dev/modules/log"
	"gitea.dev/modules/logika"
	base "gitea.dev/modules/migration"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
)

// MigrateOptions is equal to base.MigrateOptions
type MigrateOptions = base.MigrateOptions

var factories []base.DownloaderFactory

// RegisterDownloaderFactory registers a downloader factory
func RegisterDownloaderFactory(factory base.DownloaderFactory) {
	factories = append(factories, factory)
}

// IsMigrateURLAllowed checks if an URL is allowed to be migrated from
func IsMigrateURLAllowed(remoteURL string, doer *user_model.User) error {
	// Remote address can be HTTP/HTTPS/Git URL or local path.
	u, err := url.Parse(remoteURL)
	if err != nil {
		return &git.ErrInvalidCloneAddr{IsURLError: true, Host: remoteURL}
	}

	if u.Scheme == "file" || u.Scheme == "" {
		if !doer.CanImportLocal() {
			return &git.ErrInvalidCloneAddr{Host: "<LOCAL_FILESYSTEM>", IsPermissionDenied: true, LocalPath: true}
		}
		isAbs := filepath.IsAbs(u.Host + u.Path)
		if !isAbs {
			return &git.ErrInvalidCloneAddr{Host: "<LOCAL_FILESYSTEM>", IsInvalidPath: true, LocalPath: true}
		}
		isDir, err := util.IsDir(u.Host + u.Path)
		if err != nil {
			log.Error("Unable to check if %s is a directory: %v", u.Host+u.Path, err)
			return err
		}
		if !isDir {
			return &git.ErrInvalidCloneAddr{Host: "<LOCAL_FILESYSTEM>", IsInvalidPath: true, LocalPath: true}
		}

		return nil
	}

	if u.Scheme == "git" && u.Port() != "" && (strings.Contains(remoteURL, "%0d") || strings.Contains(remoteURL, "%0a")) {
		return &git.ErrInvalidCloneAddr{Host: u.Host, IsURLError: true}
	}

	if u.Opaque != "" || u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "git" {
		return &git.ErrInvalidCloneAddr{Host: u.Host, IsProtocolInvalid: true, IsPermissionDenied: true, IsURLError: true}
	}

	if err := egress.NewMigrationPolicy().CheckHostIPs(u); err != nil {
		return &git.ErrInvalidCloneAddr{Host: u.Hostname(), IsPermissionDenied: true}
	}
	return nil
}

// MigrateRepository migrate repository according MigrateOptions
func MigrateRepository(ctx context.Context, doer *user_model.User, ownerName string, opts base.MigrateOptions, messenger base.Messenger) (_ *repo_model.Repository, err error) {
	cloneScheme, cloneIsLocal := "", false
	if u, parseErr := url.Parse(opts.CloneAddr); parseErr == nil {
		cloneScheme = u.Scheme
		cloneIsLocal = u.Scheme == "file" || u.Scheme == ""
	}
	ctx, span := logika.Tracer.Start(ctx, "migrate_repository", trace.WithAttributes(
		attribute.Int64("user_id", doer.ID),
		attribute.String("migrate_service", opts.GitServiceType.Name()),
		attribute.String("migrate_clone_scheme", cloneScheme),
		attribute.Bool("migrate_clone_is_local", cloneIsLocal),
		attribute.Bool("migrate_doer_can_import_local", doer.CanImportLocal()),
		attribute.Bool("migrate_wants_issues", opts.Issues),
		attribute.Bool("migrate_wants_pull_requests", opts.PullRequests),
		attribute.Bool("migrate_wants_comments", opts.Comments),
		attribute.Bool("migrate_wants_releases", opts.Releases),
		attribute.Bool("migrate_wants_labels", opts.Labels),
		attribute.Bool("migrate_wants_milestones", opts.Milestones),
	))
	outcome := "refused_url_not_allowed"
	rolledBack := false
	var repoID int64
	defer func() {
		span.SetAttributes(
			attribute.String("outcome", outcome),
			attribute.Bool("migrate_rolled_back", rolledBack),
			attribute.Int64("repo_id", repoID),
		)
		span.End()
	}()

	err = IsMigrateURLAllowed(opts.CloneAddr, doer)
	if err != nil {
		return nil, err
	}
	if opts.LFS && len(opts.LFSEndpoint) > 0 {
		err := IsMigrateURLAllowed(opts.LFSEndpoint, doer)
		if err != nil {
			return nil, err
		}
	}
	outcome = "failed_downloader"
	downloader, err := newDownloader(ctx, ownerName, opts)
	if err != nil {
		logika.Fail(span, err)
		return nil, err
	}

	uploader := NewGiteaLocalUploader(ctx, doer, ownerName, opts.RepoName)
	uploader.gitServiceType = opts.GitServiceType

	outcome = "failed"
	if err := migrateRepository(ctx, doer, downloader, uploader, opts, messenger); err != nil {
		logika.Fail(span, util.SanitizeErrorCredentialURLs(err))
		if uploader.repo != nil {
			repoID = uploader.repo.ID
		}
		if err1 := uploader.Rollback(); err1 != nil {
			log.Error("rollback failed: %v", err1)
			outcome = "failed_rollback_failed"
			logika.Fail(span, fmt.Errorf("rollback failed: %w", util.SanitizeErrorCredentialURLs(err1)))
		} else {
			rolledBack = true
		}
		noticeMsg := fmt.Sprintf("Migrate repository (%s/%s) from %s failed: %v", ownerName, opts.RepoName, util.SanitizeCredentialURLs(opts.OriginalURL), util.SanitizeErrorCredentialURLs(err))
		if err2 := system_model.CreateRepositoryNotice(noticeMsg); err2 != nil {
			log.Error("create repository notice failed: ", err2)
			logika.Fail(span, fmt.Errorf("create repository notice failed: %w", err2))
		}
		return nil, err
	}
	outcome = "migrated"
	if uploader.repo != nil {
		repoID = uploader.repo.ID
	}
	return uploader.repo, nil
}

func newDownloader(ctx context.Context, ownerName string, opts base.MigrateOptions) (base.Downloader, error) {
	var (
		downloader base.Downloader
		err        error
	)

	for _, factory := range factories {
		if factory.GitServiceType() == opts.GitServiceType {
			downloader, err = factory.New(ctx, opts)
			if err != nil {
				return nil, err
			}
			break
		}
	}

	if downloader == nil {
		opts.Wiki = true
		opts.Milestones = false
		opts.Labels = false
		opts.Releases = false
		opts.Comments = false
		opts.Issues = false
		opts.PullRequests = false
		downloader = NewPlainGitDownloader(ownerName, opts.RepoName, opts.CloneAddr)
		log.Trace("Will migrate from git: %s", opts.OriginalURL)
	}

	if setting.Migrations.MaxAttempts > 1 {
		downloader = base.NewRetryDownloader(downloader, setting.Migrations.MaxAttempts, setting.Migrations.RetryBackoff)
	}
	return downloader, nil
}

// migrateRepository will download information and then upload it to Uploader, this is a simple
// process for small repository. For a big repository, save all the data to disk
// before upload is better
func migrateRepository(ctx context.Context, doer *user_model.User, downloader base.Downloader, uploader base.Uploader, opts base.MigrateOptions, messenger base.Messenger) error {
	if messenger == nil {
		messenger = base.NilMessenger
	}

	var tally migrationTally
	defer func() { tally.record(trace.SpanFromContext(ctx)) }()

	repo, err := downloader.GetRepoInfo(ctx)
	if err != nil {
		if !base.IsErrNotSupported(err) {
			return err
		}
		log.Info("migrating repo infos is not supported, ignored")
	}
	repo.IsPrivate = opts.Private
	repo.IsMirror = opts.Mirror
	if opts.Description != "" {
		repo.Description = opts.Description
	}
	if repo.CloneURL, err = downloader.FormatCloneURL(opts, repo.CloneURL); err != nil {
		return err
	}

	// SECURITY: If the downloader is not a RepositoryRestorer then we need to recheck the CloneURL
	if _, ok := downloader.(*RepositoryRestorer); !ok {
		// Now the clone URL can be rewritten by the downloader so we must recheck
		if err := IsMigrateURLAllowed(repo.CloneURL, doer); err != nil {
			return err
		}

		// SECURITY: Ensure that we haven't been redirected from an external to a local filesystem
		// Now we know all of these must parse
		cloneAddrURL, _ := url.Parse(opts.CloneAddr)
		cloneURL, _ := url.Parse(repo.CloneURL)

		if cloneURL.Scheme == "file" || cloneURL.Scheme == "" {
			if cloneAddrURL.Scheme != "file" && cloneAddrURL.Scheme != "" {
				return errors.New("repo info has changed from external to local filesystem")
			}
		}

		// We don't actually need to check the OriginalURL as it isn't used anywhere
	}

	log.Trace("migrating git data from %s", util.SanitizeCredentialURLs(repo.CloneURL))
	messenger("repo.migrate.migrating_git")
	if err = uploader.CreateRepo(ctx, repo, opts); err != nil {
		return err
	}
	defer uploader.Close()

	log.Trace("migrating topics")
	messenger("repo.migrate.migrating_topics")
	topics, err := downloader.GetTopics(ctx)
	if err != nil {
		if !base.IsErrNotSupported(err) {
			return err
		}
		tally.noteUnsupported("topics")
		log.Warn("migrating topics is not supported, ignored")
	}
	if len(topics) != 0 {
		if err = uploader.CreateTopics(ctx, topics...); err != nil {
			return err
		}
	}

	if opts.Milestones {
		log.Trace("migrating milestones")
		messenger("repo.migrate.migrating_milestones")
		milestones, err := downloader.GetMilestones(ctx)
		if err != nil {
			if !base.IsErrNotSupported(err) {
				return err
			}
			tally.noteUnsupported("milestones")
			log.Warn("migrating milestones is not supported, ignored")
		}
		tally.milestonesDownloaded = len(milestones)
		msBatchSize := uploader.MaxBatchInsertSize("milestone")
		for len(milestones) > 0 {
			if len(milestones) < msBatchSize {
				msBatchSize = len(milestones)
			}

			if err := uploader.CreateMilestones(ctx, milestones[:msBatchSize]...); err != nil {
				return err
			}
			tally.milestonesCreated += msBatchSize
			milestones = milestones[msBatchSize:]
		}
	}

	if opts.Labels {
		log.Trace("migrating labels")
		messenger("repo.migrate.migrating_labels")
		labels, err := downloader.GetLabels(ctx)
		if err != nil {
			if !base.IsErrNotSupported(err) {
				return err
			}
			tally.noteUnsupported("labels")
			log.Warn("migrating labels is not supported, ignored")
		}

		tally.labelsDownloaded = len(labels)
		lbBatchSize := uploader.MaxBatchInsertSize("label")
		for len(labels) > 0 {
			if len(labels) < lbBatchSize {
				lbBatchSize = len(labels)
			}

			if err := uploader.CreateLabels(ctx, labels[:lbBatchSize]...); err != nil {
				return err
			}
			tally.labelsCreated += lbBatchSize
			labels = labels[lbBatchSize:]
		}
	}

	if opts.Releases {
		log.Trace("migrating releases")
		messenger("repo.migrate.migrating_releases")
		releases, err := downloader.GetReleases(ctx)
		if err != nil {
			if !base.IsErrNotSupported(err) {
				return err
			}
			tally.noteUnsupported("releases")
			log.Warn("migrating releases is not supported, ignored")
		}

		tally.releasesDownloaded = len(releases)
		relBatchSize := uploader.MaxBatchInsertSize("release")
		for len(releases) > 0 {
			if len(releases) < relBatchSize {
				relBatchSize = len(releases)
			}

			if err = uploader.CreateReleases(ctx, releases[:relBatchSize]...); err != nil {
				return err
			}
			tally.releasesCreated += relBatchSize
			releases = releases[relBatchSize:]
		}

		// Once all releases (if any) are inserted, sync any remaining non-release tags
		if err = uploader.SyncTags(ctx); err != nil {
			return err
		}
	}

	var (
		commentBatchSize = uploader.MaxBatchInsertSize("comment")
		reviewBatchSize  = uploader.MaxBatchInsertSize("review")
	)

	supportAllComments := downloader.SupportGetRepoComments()

	if opts.Issues {
		log.Trace("migrating issues and comments")
		messenger("repo.migrate.migrating_issues")
		issueBatchSize := uploader.MaxBatchInsertSize("issue")

		// because when the migrating is running, some issues maybe removed, so after the next page
		// some of issue maybe duplicated, so we need to record the inserted issue indexes
		mapInsertedIssueIndexes := container.Set[int64]{}
		for i := 1; ; i++ {
			issues, isEnd, err := downloader.GetIssues(ctx, i, issueBatchSize)
			if err != nil {
				if !base.IsErrNotSupported(err) {
					return err
				}
				tally.noteUnsupported("issues")
				log.Warn("migrating issues is not supported, ignored")
				break
			}
			tally.issuesDownloaded += len(issues)
			for i := 0; i < len(issues); i++ {
				if mapInsertedIssueIndexes.Contains(issues[i].Number) {
					tally.issuesDuplicate++
					issues = append(issues[:i], issues[i+1:]...)
					i--
					continue
				}
				mapInsertedIssueIndexes.Add(issues[i].Number)
			}

			if err := uploader.CreateIssues(ctx, issues...); err != nil {
				return err
			}
			tally.issuesCreated += len(issues)

			if opts.Comments && !supportAllComments {
				allComments := make([]*base.Comment, 0, commentBatchSize)
				for _, issue := range issues {
					log.Trace("migrating issue %d's comments", issue.Number)
					comments, _, err := downloader.GetComments(ctx, issue)
					if err != nil {
						if !base.IsErrNotSupported(err) {
							return err
						}
						tally.noteUnsupported("comments")
						log.Warn("migrating comments is not supported, ignored")
					}

					allComments = append(allComments, comments...)
					tally.commentsDownloaded += len(comments)

					if len(allComments) >= commentBatchSize {
						if err = uploader.CreateComments(ctx, allComments[:commentBatchSize]...); err != nil {
							return err
						}

						tally.commentsCreated += commentBatchSize
						allComments = allComments[commentBatchSize:]
					}
				}

				if len(allComments) > 0 {
					if err = uploader.CreateComments(ctx, allComments...); err != nil {
						return err
					}
					tally.commentsCreated += len(allComments)
				}
			}

			if isEnd {
				break
			}
		}
	}

	if opts.PullRequests {
		log.Trace("migrating pull requests and comments")
		messenger("repo.migrate.migrating_pulls")
		prBatchSize := uploader.MaxBatchInsertSize("pullrequest")
		mapInsertedPRIndexes := container.Set[int64]{}
		for i := 1; ; i++ {
			prs, isEnd, err := downloader.GetPullRequests(ctx, i, prBatchSize)
			if err != nil {
				if !base.IsErrNotSupported(err) {
					return err
				}
				tally.noteUnsupported("pull_requests")
				log.Warn("migrating pull requests is not supported, ignored")
				break
			}
			tally.pullsDownloaded += len(prs)
			for i := 0; i < len(prs); i++ {
				if mapInsertedPRIndexes.Contains(prs[i].Number) {
					tally.pullsDuplicate++
					prs = append(prs[:i], prs[i+1:]...)
					i--
					continue
				}
				mapInsertedPRIndexes.Add(prs[i].Number)
			}

			if err := uploader.CreatePullRequests(ctx, prs...); err != nil {
				return err
			}
			tally.pullsCreated += len(prs)

			if opts.Comments {
				if !supportAllComments {
					// plain comments
					allComments := make([]*base.Comment, 0, commentBatchSize)
					for _, pr := range prs {
						log.Trace("migrating pull request %d's comments", pr.Number)
						comments, _, err := downloader.GetComments(ctx, pr)
						if err != nil {
							if !base.IsErrNotSupported(err) {
								return err
							}
							tally.noteUnsupported("comments")
							log.Warn("migrating comments is not supported, ignored")
						}

						allComments = append(allComments, comments...)
						tally.commentsDownloaded += len(comments)

						if len(allComments) >= commentBatchSize {
							if err = uploader.CreateComments(ctx, allComments[:commentBatchSize]...); err != nil {
								return err
							}
							tally.commentsCreated += commentBatchSize
							allComments = allComments[commentBatchSize:]
						}
					}
					if len(allComments) > 0 {
						if err = uploader.CreateComments(ctx, allComments...); err != nil {
							return err
						}
						tally.commentsCreated += len(allComments)
					}
				}

				// migrate reviews
				allReviews := make([]*base.Review, 0, reviewBatchSize)
				for _, pr := range prs {
					reviews, err := downloader.GetReviews(ctx, pr)
					if err != nil {
						if !base.IsErrNotSupported(err) {
							return err
						}
						tally.noteUnsupported("reviews")
						log.Warn("migrating reviews is not supported, ignored")
						break
					}

					allReviews = append(allReviews, reviews...)
					tally.reviewsDownloaded += len(reviews)

					if len(allReviews) >= reviewBatchSize {
						if err = uploader.CreateReviews(ctx, allReviews[:reviewBatchSize]...); err != nil {
							return err
						}
						tally.reviewsCreated += reviewBatchSize
						allReviews = allReviews[reviewBatchSize:]
					}
				}
				if len(allReviews) > 0 {
					if err = uploader.CreateReviews(ctx, allReviews...); err != nil {
						return err
					}
					tally.reviewsCreated += len(allReviews)
				}
			}

			if isEnd {
				break
			}
		}
		if len(mapInsertedPRIndexes) > 0 {
			// The pull requests migrating process may created head branches in the base repository
			// because head repository maybe a fork one which will not be migrated. So that we need
			// to sync branches again.
			log.Trace("syncing branches after migrating pull requests")
			if err = uploader.SyncBranches(ctx); err != nil {
				return err
			}
		}
	}

	if opts.Comments && supportAllComments {
		log.Trace("migrating comments")
		for i := 1; ; i++ {
			comments, isEnd, err := downloader.GetAllComments(ctx, i, commentBatchSize)
			if err != nil {
				return err
			}

			tally.commentsDownloaded += len(comments)
			if err := uploader.CreateComments(ctx, comments...); err != nil {
				return err
			}
			tally.commentsCreated += len(comments)

			if isEnd {
				break
			}
		}
	}

	return uploader.Finish(ctx)
}

// migrationTally counts what each kind of item did on its way through a migration: downloaded from the source,
// dropped as a duplicate the source's paging repeated, and created in the new repository.
type migrationTally struct {
	milestonesDownloaded, milestonesCreated int
	labelsDownloaded, labelsCreated         int
	releasesDownloaded, releasesCreated     int
	issuesDownloaded, issuesDuplicate       int
	issuesCreated                           int
	pullsDownloaded, pullsDuplicate         int
	pullsCreated                            int
	commentsDownloaded, commentsCreated     int
	reviewsDownloaded, reviewsCreated       int
	unsupported                             []string
}

func (t *migrationTally) noteUnsupported(kind string) {
	if !slices.Contains(t.unsupported, kind) {
		t.unsupported = append(t.unsupported, kind)
	}
}

func (t *migrationTally) record(span trace.Span) {
	span.SetAttributes(
		attribute.Int("migrate_milestones_downloaded", t.milestonesDownloaded),
		attribute.Int("migrate_milestones_created", t.milestonesCreated),
		attribute.Int("migrate_labels_downloaded", t.labelsDownloaded),
		attribute.Int("migrate_labels_created", t.labelsCreated),
		attribute.Int("migrate_releases_downloaded", t.releasesDownloaded),
		attribute.Int("migrate_releases_created", t.releasesCreated),
		attribute.Int("migrate_issues_downloaded", t.issuesDownloaded),
		attribute.Int("migrate_issues_duplicate", t.issuesDuplicate),
		attribute.Int("migrate_issues_created", t.issuesCreated),
		attribute.Int("migrate_pulls_downloaded", t.pullsDownloaded),
		attribute.Int("migrate_pulls_duplicate", t.pullsDuplicate),
		attribute.Int("migrate_pulls_created", t.pullsCreated),
		attribute.Int("migrate_comments_downloaded", t.commentsDownloaded),
		attribute.Int("migrate_comments_created", t.commentsCreated),
		attribute.Int("migrate_reviews_downloaded", t.reviewsDownloaded),
		attribute.Int("migrate_reviews_created", t.reviewsCreated),
		attribute.StringSlice("migrate_unsupported_kinds", t.unsupported),
	)
}
