package overlays

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLocalMeliStreamSurvivesUIRollouts(t *testing.T) {
	manifest := render(t, "local")
	var ingress struct {
		Metadata struct{ Annotations map[string]string }
		Spec     struct {
			Rules []struct {
				Host string
				HTTP struct {
					Paths []struct {
						grpcPathRule `yaml:",inline"`
						PathType     string `yaml:"pathType"`
					}
				}
			}
		}
	}
	namedDocument(t, manifest, "Ingress", "meli-stream-front-door", &ingress)
	require.Len(t, ingress.Spec.Rules, 1)
	rule := ingress.Spec.Rules[0]
	require.Equal(t, "meli."+committedDomain, rule.Host)
	require.Len(t, rule.HTTP.Paths, 1)
	path := rule.HTTP.Paths[0]
	require.Equal(t, "/memql/ws", path.Path)
	require.Equal(t, "Exact", path.PathType)
	require.Equal(t, "bff-http", path.Backend.Service.Name)
	require.Equal(t, 8085, path.Backend.Service.Port.Number)
	require.Equal(t, "memql-meli-stream-headers@kubernetescrd",
		ingress.Metadata.Annotations["traefik.ingress.kubernetes.io/router.middlewares"])
	var middleware struct {
		Spec struct {
			Headers struct {
				CustomRequestHeaders map[string]string `yaml:"customRequestHeaders"`
			}
		}
	}
	namedDocument(t, manifest, "Middleware", "meli-stream-headers", &middleware)
	require.Equal(t, map[string]string{"Cookie": ""}, middleware.Spec.Headers.CustomRequestHeaders)
}
