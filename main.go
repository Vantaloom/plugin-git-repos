// Binary `vantaloom-plugin-git-repos` serves `GitReposService` out-of-process over stdio Yamux.
package main

import (
	"net/http"

	"vantaloom.dev/plugins/git-repos/service"
	"vantaloom.dev/proto/gen/vantaloom/plugins/git_repos/v1/git_reposv1connect"
	"vantaloom.dev/sdk/go/plugin"
	"vantaloom.dev/sdk/go/transport"
)

func main() {
	plugin.Run("builtin.git-repos", func(env plugin.RuntimeEnv, _ *plugin.Scope, mux *http.ServeMux) error {
		svc := service.NewHandlerWithOptions(service.Options{
			DataDir: env.DataDir,
			NodeID:  env.EffectiveNodeID(),
		})
		path, h := git_reposv1connect.NewGitReposServiceHandler(svc, transport.DefaultHandlerOptions()...)
		mux.Handle(path, h)
		return nil
	})
}
