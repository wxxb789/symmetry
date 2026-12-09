defmodule SymmetryControl.Accounts.EntraJwks do
  @moduledoc """
  Supervised JWKS poller for the configured Microsoft Entra tenant.

  `joken_jwks` performs the refresh/backoff cycle; Symmetry supplies only the
  tenant discovery URL and pins the signing algorithm to RS256.
  """

  use JokenJwks.DefaultStrategyTemplate

  def init_opts(opts) do
    opts = Keyword.put_new(opts, :explicit_alg, "RS256")

    case SymmetryControl.Settings.jwks_url() do
      nil -> opts
      url -> Keyword.put(opts, :jwks_url, url)
    end
  end
end
