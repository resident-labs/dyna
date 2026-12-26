package githubwrites

import (
	"net/url"
	"regexp"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/vektah/gqlparser/v2/ast"
)

// This API is available to arbitrary programs, unlike MCP where the server constructs
// requests. Match complete routes. In particular, no wildcard below user, org or repo.
const apiName = `[A-Za-z0-9_.-]+`

var profile = regexp.MustCompile(`^/(user|(users|orgs)/` + apiName + `)$`)
var readRoutes = regexp.MustCompile(`^/(` + strings.Join([]string{
	`user/(repos|starred|orgs|teams)`, `users/` + apiName + `/(repos|starred|gists)`,
	`orgs/` + apiName + `/(repos|teams|issue-types|issue-fields|security-advisories)`,
	`(orgs|enterprises)/` + apiName + `/(properties/schema|rulesets(/[0-9]+)?)`,
	`orgs/` + apiName + `/rulesets/rule-suites(/[0-9]+)?`,
	`orgs/` + apiName + `/teams/` + apiName + `(/members)?`,
	`(users|orgs)/` + apiName + `/projectsV2(/[0-9]+(/(fields|items)(/[0-9]+)?)?)?`,
	`notifications(/threads/[0-9]+)?`, `gists(/[a-fA-F0-9]+)?`, `advisories(/` + apiName + `)?`,
	`search/(code|commits|issues|repositories|users)`, `rate_limit`,
}, "|") + `)$`)

var branchRules = regexp.MustCompile(`^(/repos/` + apiName + `/` + apiName + `/rules/branches/)(.+)$`)
var actionDownloads = regexp.MustCompile(`^/repos/` + apiName + `/` + apiName + `/actions/((runs/[0-9]+(/attempts/[0-9]+)?|jobs/[0-9]+)/logs|artifacts/[0-9]+/zip)$`)

var repoReads = regexp.MustCompile(`^/repos/` + apiName + `/` + apiName + `(/(` + strings.Join([]string{
	`issues(/[0-9]+(/(comments|events|labels|timeline|sub_issues|parent|semantically_similar|dependencies/(blocked_by|blocking)))?)?`,
	`(issues|pulls)/comments(/[0-9]+)?`, `pulls(/[0-9]+(/(comments|commits|files|reviews(/[0-9]+(/comments)?)?))?)?`,
	`labels(/[^/]+)?`, `milestones(/[0-9]+)?`, `collaborators`, `issue-types`, `notifications`, `properties/values`,
	`rulesets(/[0-9]+|/rule-suites(/[0-9]+)?)?`,
	`commits(/` + apiName + `(/(comments|pulls|check-runs|check-suites|statuses|status))?)?`, `compare/.+`, `statuses/` + apiName,
	`branches(/` + apiName + `)?`, `tags`, `releases(/(latest|[0-9]+|tags/.+))?`, `contents(/.+)?`, `readme`,
	`git/(trees|blobs|commits|tags)/` + apiName, `git/refs`, `git/(ref|refs|matching-refs)/.+`,
	`actions/(runs|workflows)`, `actions/workflows/` + apiName + `(/runs)?`,
	`actions/runs/[0-9]+(/attempts/[0-9]+)?(/(jobs|artifacts))?`, `actions/jobs/[0-9]+`, `actions/runs/[0-9]+/timing`,
	`check-runs/[0-9]+(/annotations)?`, `check-suites/[0-9]+(/check-runs)?`,
	`(code-scanning|dependabot|secret-scanning)/alerts(/[0-9]+)?`, `code-quality/findings(/[0-9]+)?`, `security-advisories(/` + apiName + `)?`,
}, "|") + `))?$`)

func names(list string) map[string]bool {
	set := make(map[string]bool)
	for _, name := range strings.Fields(list) {
		set[name] = true
	}
	return set
}

var readParams = names(`page per_page before after since until direction sort order advanced_search search_type state reason labels milestone creator mentioned assignee
 filter head base sha path ref recursive q type affiliation visibility org owner branch actor event status created check_suite_id
 exclude_pull_requests pull_request head_sha name check_name app_id author committer all participating extended protected
 severity resolution secret_type validity tool_name tool_guid include_parents language ecosystem package affects ghsa_id cve_id
 published updated withdrawn is_withdrawn modified cwes threshold fields includes_parents repository_name time_period actor_name
 rule_suite_result evaluate_status`)

func allowedRead(u *url.URL) bool {
	if !profile.MatchString(u.Path) && !readRoutes.MatchString(u.Path) && !repoReads.MatchString(u.Path) && !actionDownloads.MatchString(u.Path) && !branchRules.MatchString(u.Path) {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return false
	}
	for key := range query {
		if !readParams[key] {
			return false
		}
	}
	return true
}

// Field names, never aliases. A new GitHub field is unavailable until reviewed.
// This includes selections on mutation payloads and on every named fragment.
var readFields = names(`
 __typename __type enumValues fields id databaseId login name nameWithOwner title body text description slug url resourcePath avatarUrl
 createdAt updatedAt closedAt publishedAt submittedAt createdBy lastEditedAt editedAt editor createdDate
 node nodes edges cursor pageInfo hasNextPage hasPreviousPage endCursor startCursor totalCount issueCount repositoryCount userCount
 rateLimit cost limit remaining resetAt viewer user users organization organizations team teams members owner author authorAssociation
 repository repositories repositoryOwner resource search isArchived isPrivate isFork isEmpty visibility viewerPermission viewerCanUpdate
 viewerCanDelete viewerDidAuthor viewerCanReact viewerSubscription isInOrganization isDisabled isLocked hasIssuesEnabled hasWikiEnabled
 hasDiscussionsEnabled hasProjectsEnabled homepageUrl defaultBranchRef parent forkCount stargazerCount diskUsage pushedAt primaryLanguage
 languages color licenseInfo license key spdxId repositoryTopics topic watchers collaborators permission assignableUsers mentionableUsers
 issue issueComment issueOrPullRequest issues number state stateReason closed labels label milestone milestones dueOn assignees assignedActors
 issueType issueTypes issueField isIssueField issueFields issueFieldValues fullDatabaseId priority closedByPullRequestsReferences
 subIssues subIssuesSummary total completed percentCompleted blockedBy blocking comments commentEdge includesCreatedEdit
 isMinimized minimizedReason reactionGroups reactions content viewerHasReacted timelineItems participants locked activeLockReason
 pullRequest pullRequests isDraft isCrossRepository headRefName headRefOid headRef headRepository headRepositoryOwner baseRef baseRefName
 baseRefOid baseRepository mergeable merged mergedAt mergedBy mergeCommit mergeStateStatus maintainerCanModify additions deletions changedFiles
 autoMergeRequest authorEmail commitBody commitHeadline mergeMethod enabledAt enabledBy reviewDecision reviewRequests requestedReviewer
 reviewers latestReviews reviews reviewThreads pullRequestReview pullRequestReviewThread isResolved isOutdated isCollapsed thread resolvedBy line originalLine startLine originalStartLine
 refs ref target oid abbreviatedOid commit commits history tree entries object path files changeType mode byteSize isBinary
 message messageHeadline messageBody committedDate authoredDate authors committer parents blame ranges startingLine endingLine age
 count checkRunCount checkRunCountsByState statusContextCount statusContextCountsByState
 event isRequired statusCheckRollup status contexts context targetUrl checkSuite checkSuites checkRuns workflow workflowRun conclusion startedAt completedAt detailsUrl
 release releases latestRelease isLatest immutable tagName tag isPrerelease releaseAssets downloadUrl downloadCount size contentType
 discussion discussions discussionCategories category answer answerChosenAt replies upvoteCount isAnswered isAnswer
 project projectV2 projectsV2 projectItems projectV2Item item items field fieldValues fieldValueByName dataType value options optionId
 statusUpdates targetDate views layout filter visibleFields startDate duration iterationId date shortDescription public readme configuration iterations completedIterations
 securityAdvisories securityAdvisory securityVulnerabilities ghsaId severity summary identifiers references withdrawnAt
 clientMutationId`)

// A node ID can name objects outside the read surface. A generic field such
// as name or key must not make a fragment on an enterprise or key readable.
var readTypes = names(`Query Node Actor User Bot Team Organization RepositoryOwner Repository Ref Commit Tree Blob Tag Release
 IssueFieldText IssueFieldNumber IssueFieldDate IssueFieldSingleSelect
 IssueFieldTextValue IssueFieldNumberValue IssueFieldDateValue IssueFieldSingleSelectValue
 Issue IssueComment IssueType Label Milestone PullRequest PullRequestReview PullRequestReviewThread PullRequestReviewComment
 Discussion DiscussionComment DiscussionCategory Gist StatusContext CheckRun CheckSuite Workflow WorkflowRun SecurityAdvisory
 ProjectV2 ProjectV2StatusUpdate ProjectV2View DraftIssue ProjectV2Item
 ProjectV2Field ProjectV2IterationField ProjectV2MultiSelectField ProjectV2SingleSelectField
 ProjectV2ItemFieldDateValue ProjectV2ItemFieldIterationValue ProjectV2ItemFieldLabelValue ProjectV2ItemFieldMilestoneValue
 ProjectV2ItemFieldNumberValue ProjectV2ItemFieldPullRequestValue ProjectV2ItemFieldRepositoryValue ProjectV2ItemFieldReviewerValue
 ProjectV2ItemFieldSingleSelectValue ProjectV2ItemFieldTextValue ProjectV2ItemFieldUserValue`)

var onlyChild = map[string]string{"branchProtectionRule": "requiresStrictStatusChecks", "creator": "login"}

func (c *cliRequest) checkSelections(set ast.SelectionSet, condition string) *Refusal {
	if condition != "" && !readTypes[condition] {
		return refuse(contract.GitHubWriteFieldNotAllowed, "GraphQL type %s is not available through gh", condition)
	}
	for _, sel := range set {
		var nested ast.SelectionSet
		var on string
		switch s := sel.(type) {
		case *ast.Field:
			// gh pr status needs one boolean, and project status updates only the creator's login.
			if want := onlyChild[s.Name]; want != "" && len(s.SelectionSet) == 1 {
				if child, ok := s.SelectionSet[0].(*ast.Field); ok && child.Name == want && len(child.SelectionSet) == 0 {
					continue
				}
			}
			if s.Name == "issueFields" || s.Name == "issueFieldValues" || s.Name == "issueField" || s.Name == "isIssueField" {
				c.issueFields = true
			}
			// Only gh pr merge asks for it, before it sends the merge.
			if s.Name == "isInMergeQueue" {
				return refuse(contract.GitHubWriteMerge, "gh pr merge doesn't run from a box, and nothing was merged. A council member runs the same command on the engine host, with bash and its host field, adding -R OWNER/REPO. Anyone else asks the agent that gave them the work")
			}
			if !readFields[s.Name] {
				return refuse(contract.GitHubWriteFieldNotAllowed, "GraphQL field %s is not available through gh", s.Name)
			}
			nested = s.SelectionSet
		case *ast.InlineFragment:
			nested, on = s.SelectionSet, s.TypeCondition
		case *ast.FragmentSpread:
			// Check each definition once, without expanding cycles or repeated spreads.
			continue
		}
		if problem := c.checkSelections(nested, on); problem != nil {
			return problem
		}
	}
	return nil
}
