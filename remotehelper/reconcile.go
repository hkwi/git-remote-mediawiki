package remotehelper

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"git-remote-mediawiki/client"
)

const reconcileCheckpointTrailer = "MediaWiki-Reconcile-Base-Revision: "

func reconcileRef(remote string) string {
	return "refs/mediawiki-reconcile/" + remote + "/master"
}

func reconcileCheckpoint(remote, importRef string) (int, error) {
	marker, err := optionalReconcileRef(reconcileRef(remote))
	if err != nil || marker == "" {
		return 0, err
	}
	tip, _, err := gitExec("rev-parse", "--verify", "--quiet", importRef)
	if err != nil || strings.TrimSpace(tip) != marker {
		return 0, nil
	}
	message, err := reconcileGit("show", "-s", "--format=%B", strings.TrimSpace(tip))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(message, "\n") {
		if strings.HasPrefix(line, reconcileCheckpointTrailer) {
			n, err := strconv.Atoi(strings.TrimPrefix(line, reconcileCheckpointTrailer))
			if err == nil && n > 0 {
				return n, nil
			}
			break
		}
	}
	return 0, fmt.Errorf("invalid revision checkpoint on reconciled ref %s", importRef)
}

func checkReconciledPushBase(remote, base, commit string) error {
	marker, err := optionalReconcileRef(reconcileRef(remote))
	if err != nil || marker == "" {
		return err
	}
	if _, err := reconcileGit("merge-base", "--is-ancestor", marker, base); err != nil {
		return fmt.Errorf("Wiki base does not contain the reconcile commit %s", marker)
	}
	if _, err := reconcileGit("merge-base", "--is-ancestor", base, commit); err != nil {
		return fmt.Errorf("push does not contain the synchronized Wiki base %s", base)
	}
	return nil
}

type reconcilePlan struct {
	Remove []string
	Add    map[string]string
}

func wikiPagePath(title string) string {
	return client.SmudgeFilename(title) + ".mw"
}

func currentWikiPages(inventory client.PageInventory, remote string) (map[string]client.PageState, error) {
	titles, categories, namespaces := trackingConfig(remote)
	if len(titles)+len(categories)+len(namespaces) == 0 {
		namespaces = []string{"(Main)"}
	}
	byPath := make(map[string]client.PageState)
	add := func(p client.PageState) error {
		if p.Missing {
			return nil
		}
		path := wikiPagePath(p.Title)
		if strings.ContainsAny(path, "/\x00") {
			return fmt.Errorf("invalid Wiki path for %q", p.Title)
		}
		if previous, ok := byPath[path]; ok && (previous.ID != p.ID || previous.Title != p.Title) {
			return fmt.Errorf("multiple Wiki pages map to %q", path)
		}
		byPath[path] = p
		return nil
	}
	explicit, err := inventory.Lookup(titles, false)
	if err != nil {
		return nil, err
	}
	for _, page := range explicit {
		if err := add(page); err != nil {
			return nil, err
		}
	}
	for _, category := range categories {
		pages, err := inventory.Category(category)
		if err != nil {
			return nil, fmt.Errorf("category %q: %w", category, err)
		}
		for _, page := range pages {
			if err := add(page); err != nil {
				return nil, err
			}
		}
	}
	seenNamespaces := make(map[int]bool)
	var namespaceIDs map[string]int
	// Revision imports also accept File: pages outside configured scopes.
	for index, ns := range append(namespaces, "6") {
		name := strings.ReplaceAll(ns, "_", " ")
		id, parseErr := strconv.Atoi(name)
		if parseErr != nil && name != "(Main)" && name != "Main" {
			if namespaceIDs == nil {
				namespaceIDs, err = inventory.NamespaceIDs()
				if err != nil {
					return nil, err
				}
			}
			var found bool
			id, found = namespaceIDs[name]
			if !found {
				return nil, fmt.Errorf("unknown Wiki namespace %q", ns)
			}
		}
		if id < 0 {
			return nil, fmt.Errorf("cannot list virtual namespace %q", ns)
		}
		if seenNamespaces[id] {
			continue
		}
		seenNamespaces[id] = true
		pages, err := inventory.Namespace(id)
		if err != nil {
			return nil, fmt.Errorf("namespace %q: %w", ns, err)
		}
		for _, page := range pages {
			if index == len(namespaces) && !strings.HasPrefix(page.Title, "File:") {
				continue
			}
			if err := add(page); err != nil {
				return nil, err
			}
		}
	}
	return byPath, nil
}

const wikiBlobPrefix = "100644 blob "

func planReconcile(tree map[string]string, wanted map[string]client.PageState, inventory client.PageInventory) (reconcilePlan, error) {
	plan := reconcilePlan{Add: make(map[string]string)}
	var addTitles []string
	for path, page := range wanted {
		if entry, exists := tree[path]; !exists {
			addTitles = append(addTitles, page.Title)
		} else if !strings.HasPrefix(entry, wikiBlobPrefix) {
			return reconcilePlan{}, fmt.Errorf("Wiki path %q conflicts with a non-page tree entry", path)
		}
	}
	sort.Strings(addTitles)
	additions, err := inventory.Lookup(addTitles, true)
	if err != nil {
		return reconcilePlan{}, err
	}
	for _, title := range addTitles {
		page := additions[title]
		path := wikiPagePath(title)
		if page.Missing || page.ID != wanted[path].ID || page.Title != title || page.Content == nil {
			return reconcilePlan{}, fmt.Errorf("Wiki page %q changed during inventory; no changes applied", title)
		}
		plan.Add[path] = *page.Content
	}

	var oldTitles []string
	for path, entry := range tree {
		if _, present := wanted[path]; present || !strings.HasSuffix(path, ".mw") || !strings.HasPrefix(entry, wikiBlobPrefix) {
			continue
		}
		title := client.FilenameToTitle(path)
		if wikiPagePath(title) != path {
			return reconcilePlan{}, fmt.Errorf("cannot verify Wiki title for path %q", path)
		}
		oldTitles = append(oldTitles, title)
	}
	sort.Strings(oldTitles)
	checked, err := inventory.Lookup(oldTitles, false)
	if err != nil {
		return reconcilePlan{}, err
	}
	for _, title := range oldTitles {
		page := checked[title]
		if page.Missing && wikiPagePath(page.Title) == wikiPagePath(title) {
			plan.Remove = append(plan.Remove, wikiPagePath(title))
		}
	}
	sort.Strings(plan.Remove)
	return plan, nil
}

func reconcileWiki(w, ew io.Writer, remote string, apply bool) error {
	importRef := "refs/mediawiki/" + remote + "/master"
	markerRef := reconcileRef(remote)
	if _, err := reconcileGit("check-ref-format", importRef); err != nil {
		return fmt.Errorf("invalid remote name %q", remote)
	}
	rawURL, err := reconcileGit("remote", "get-url", "--", remote)
	if err != nil {
		return err
	}
	remoteURL := strings.TrimSpace(rawURL)
	rawURL = strings.TrimPrefix(remoteURL, "mediawiki::")
	parsed, err := url.Parse(rawURL)
	if err != nil || rawURL == remoteURL || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("remote %q must use a mediawiki::http(s) URL", remote)
	}
	if getShallow(remote) {
		return fmt.Errorf("reconcile requires revision-based import for %q", remote)
	}
	base, err := reconcileGit("rev-parse", "--verify", importRef)
	if err != nil {
		return fmt.Errorf("no imported Wiki tree for %q; fetch first: %w", remote, err)
	}
	base = strings.TrimSpace(base)
	marker, err := optionalReconcileRef(markerRef)
	if err != nil {
		return err
	}
	revid, err := getLastLocalRevision(remote)
	if err != nil {
		return err
	}
	if revid <= 0 {
		return fmt.Errorf("no known revision checkpoint for %q; fetch first", remote)
	}
	tree, err := readWikiTree(base)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	apiURL := normalizeAPIURL(rawURL)
	httpClient, _, err := importHTTPClient(ctx, ew, remote, apiURL, rawURL)
	if err != nil {
		return err
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	boundedClient := *httpClient
	if boundedClient.Timeout == 0 || boundedClient.Timeout > 30*time.Second {
		boundedClient.Timeout = 30 * time.Second
	}
	inventory := client.PageInventory{Context: ctx, HTTPClient: &boundedClient, APIURL: apiURL}
	wanted, err := currentWikiPages(inventory, remote)
	if err != nil {
		return err
	}
	plan, err := planReconcile(tree, wanted, inventory)
	if err != nil {
		return err
	}

	added := make([]string, 0, len(plan.Add))
	for path := range plan.Add {
		added = append(added, path)
	}
	sort.Strings(added)
	for _, path := range added {
		fmt.Fprintf(w, "A %s\n", path)
	}
	for _, path := range plan.Remove {
		fmt.Fprintf(w, "D %s\n", path)
	}
	fmt.Fprintf(w, "%d additions, %d removals\n", len(added), len(plan.Remove))
	if len(added)+len(plan.Remove) == 0 {
		return nil
	}
	if !apply {
		fmt.Fprintln(w, "Dry run; use --apply to update the local Wiki import ref.")
		return nil
	}
	commit, err := applyReconcile(base, importRef, markerRef, marker, revid, tree, plan)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "Updated %s to %s; run git fetch %s to update remote-tracking branches.\n", importRef, commit, remote)
	return nil
}

func readWikiTree(base string) (map[string]string, error) {
	out, err := reconcileGit("ls-tree", "-z", base)
	if err != nil {
		return nil, err
	}
	entries := make(map[string]string)
	for _, line := range splitNULPaths(out) {
		entry, path, ok := strings.Cut(line, "\t")
		if !ok {
			return nil, fmt.Errorf("invalid ls-tree entry")
		}
		entries[path] = entry
	}
	return entries, nil
}

func applyReconcile(base, importRef, markerRef, marker string, revid int, entries map[string]string, plan reconcilePlan) (string, error) {
	for path, content := range plan.Add {
		oid, err := reconcileGitInput(content, "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		entries[path] = wikiBlobPrefix + strings.TrimSpace(oid)
	}
	for _, path := range plan.Remove {
		delete(entries, path)
	}
	var input strings.Builder
	for path, entry := range entries {
		fmt.Fprintf(&input, "%s\t%s\x00", entry, path)
	}
	tree, err := reconcileGitInput(input.String(), "mktree", "-z")
	if err != nil {
		return "", err
	}
	commit, err := reconcileGit("-c", "user.name=git-mediawiki", "-c", "user.email=git-mediawiki@localhost",
		"commit-tree", strings.TrimSpace(tree), "-p", base, "-m", "Reconcile current Wiki pages",
		"-m", reconcileCheckpointTrailer+strconv.Itoa(revid))
	if err != nil {
		return "", err
	}
	commit = strings.TrimSpace(commit)
	if marker == "" {
		marker = strings.Repeat("0", len(base))
	}
	updates := fmt.Sprintf("update %s %s %s\nupdate %s %s %s\n", importRef, commit, base, markerRef, commit, marker)
	if _, err := reconcileGitInput(updates, "update-ref", "--stdin"); err != nil {
		return "", err
	}
	return commit, nil
}

func optionalReconcileRef(ref string) (string, error) {
	out, err := reconcileGit("for-each-ref", "--format=%(objectname) %(refname)", "--", ref)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		oid, name, _ := strings.Cut(line, " ")
		if name == ref {
			return oid, nil
		}
	}
	return "", nil
}

func reconcileGit(args ...string) (string, error) {
	out, stderr, err := gitExec(args...)
	return reportReconcileGit(out, stderr, err, args)
}

func reconcileGitInput(input string, args ...string) (string, error) {
	out, stderr, err := gitExecWithStdin(input, args...)
	return reportReconcileGit(out, stderr, err, args)
}

func reportReconcileGit(out, stderr string, err error, args []string) (string, error) {
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr))
	}
	return out, nil
}
