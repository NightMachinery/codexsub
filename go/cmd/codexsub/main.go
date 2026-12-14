// Command codexsub logs in ChatGPT accounts, lists them, reads the catalog
// and asks one question, the Go twin of `python -m codexsub`.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	codexsub "github.com/NightMachinery/codexsub/go"
)

func usage() {
	fmt.Fprintln(os.Stderr, `usage: codexsub [-store DIR] login [-owner TEXT]
       codexsub [-store DIR] accounts
       codexsub [-store DIR] models
       codexsub [-store DIR] ask [-model M] [-effort E] [-search] PROMPT

The store defaults to $CODEXSUB_STORE or ~/.codexsub.`)
	os.Exit(2)
}

func main() {
	store := os.Getenv("CODEXSUB_STORE")
	if store == "" {
		store = "~/.codexsub"
	}
	flag.StringVar(&store, "store", store, "store directory")
	flag.Usage = usage
	flag.Parse()
	if flag.NArg() == 0 {
		usage()
	}
	pool := codexsub.NewPool(store)
	ctx := context.Background()
	var err error
	switch flag.Arg(0) {
	case "login":
		err = login(ctx, pool, flag.Args()[1:])
	case "accounts":
		err = accounts(pool)
	case "models":
		err = models(ctx, pool)
	case "ask":
		err = ask(ctx, pool, flag.Args()[1:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func login(ctx context.Context, pool *codexsub.Pool, args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	owner := fs.String("owner", "", "who logged it in (free text)")
	fs.Parse(args)
	l, err := codexsub.StartLogin(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("Open %s and enter the code %s within 15 minutes.\n", l.URL, l.UserCode)
	payload, err := codexsub.CompleteLogin(ctx, l)
	if err != nil {
		return err
	}
	var ownerID any
	if *owner != "" {
		ownerID = *owner
	}
	a, err := pool.Add(payload, ownerID)
	if err != nil {
		return err
	}
	fmt.Printf("Logged in %s.\n", a.Label())
	return nil
}

func accounts(pool *codexsub.Pool) error {
	list, err := pool.Accounts()
	if err != nil {
		return err
	}
	for _, a := range list {
		line := a.AccountID + "  " + a.Label()
		if until, _ := pool.SpentUntil(a.AccountID); !until.IsZero() {
			line += "  spent until " + until.Format("2006-01-02 15:04 UTC")
		}
		fmt.Println(line)
	}
	return nil
}

func models(ctx context.Context, pool *codexsub.Pool) error {
	a, err := pool.Active()
	if err != nil {
		return err
	}
	if a == nil {
		list, _ := pool.Accounts()
		if len(list) == 0 {
			return fmt.Errorf("%s", pool.NoAccount)
		}
		a = &list[0]
	}
	token, account, err := pool.Credentials(ctx, a.AccountID)
	if err != nil {
		return err
	}
	catalog, err := codexsub.FetchCatalog(ctx, token, account)
	if err != nil {
		return err
	}
	aliases := codexsub.NewAliases(pool)
	changes, err := aliases.Apply(catalog)
	if err != nil {
		return err
	}
	for _, c := range changes {
		fmt.Println(c.Message())
	}
	for _, e := range catalog {
		fmt.Printf("%v  visibility=%v  api=%v\n", e["slug"], e["visibility"], e["supported_in_api"])
	}
	for _, id := range aliases.IDs() {
		r, _ := aliases.ResolutionFor(id)
		fmt.Printf("%s -> %s  levels: %v\n", id, r.Slug, r.ReasoningLevels)
	}
	return nil
}

func ask(ctx context.Context, pool *codexsub.Pool, args []string) error {
	fs := flag.NewFlagSet("ask", flag.ExitOnError)
	model := fs.String("model", "gpt-luna-latest", "alias or slug")
	effort := fs.String("effort", "", "reasoning effort")
	search := fs.Bool("search", false, "allow hosted web search")
	instructions := fs.String("instructions", "Answer briefly.", "system instructions")
	fs.Parse(args)
	if fs.NArg() != 1 {
		usage()
	}
	aliases := codexsub.NewAliases(pool)
	if err := aliases.Load(); err != nil {
		return err
	}
	req := codexsub.Request{Model: *model, Effort: *effort, Instructions: *instructions, Input: fs.Arg(0)}
	if *search {
		req.Tools = []map[string]any{{"type": "web_search"}}
	}
	result, err := codexsub.Complete(ctx, pool, aliases, req)
	if err != nil {
		return err
	}
	fmt.Println(result.Text)
	fmt.Fprintf(os.Stderr, "[%s, %d searches, usage %+v]\n", result.Model, result.WebSearches, result.Usage)
	return nil
}
