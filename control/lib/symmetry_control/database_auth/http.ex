defmodule SymmetryControl.DatabaseAuth.Http do
  @moduledoc false
  @behaviour SymmetryControl.DatabaseAuth.Provider

  alias SymmetryControl.DatabaseAuth
  alias SymmetryControl.DatabaseAuth.HttpClient
  alias SymmetryControl.DatabaseAuth.TokenResponse

  @impl true
  def fetch(%{url: url} = auth, _connection) do
    with {:ok, body} <- HttpClient.get_json(url, []) do
      TokenResponse.parse(body, DatabaseAuth.now(auth))
    end
  end
end
