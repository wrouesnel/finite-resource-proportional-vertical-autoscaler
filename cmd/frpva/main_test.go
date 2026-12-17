package main

import (
	"io"
	"os"
	"strings"
	"testing"

	. "gopkg.in/check.v1"

	"github.com/wrouesnel/finite-resource-proportional-vertical-autoscaler/version"
)

func Test(t *testing.T) { TestingT(t) }

type MainSuite struct{}

var _ = Suite(&MainSuite{})

func (s *MainSuite) TestMainRunsTheEntrypointWithTheCommandLine(c *C) {
	args, stdout := os.Args, os.Stdout
	defer func() { os.Args, os.Stdout, exit = args, stdout, os.Exit }()

	r, w, err := os.Pipe()
	c.Assert(err, IsNil)
	os.Args, os.Stdout = []string{"frpva", "--version"}, w
	code := -1
	exit = func(c int) { code = c }

	main()
	c.Assert(w.Close(), IsNil)
	out, err := io.ReadAll(r)
	c.Assert(err, IsNil)

	c.Check(code, Equals, 0)
	c.Check(strings.TrimSpace(string(out)), Equals, version.Version)
}
