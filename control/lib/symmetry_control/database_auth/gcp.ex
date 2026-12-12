defmodule SymmetryControl.DatabaseAuth.Gcp do
  @moduledoc false
  @behaviour SymmetryControl.DatabaseAuth.Provider

  alias SymmetryControl.DatabaseAuth
  alias SymmetryControl.DatabaseAuth.HttpClient
  alias SymmetryControl.DatabaseAuth.TokenResponse

  @impl true
  def fetch(%{metadata_url: metadata_url, service_account: service_account} = auth, _connection)
      when is_binary(metadata_url) and is_binary(service_account) do
    url =
      String.trim_trailing(metadata_url, "/") <>
        "/computeMetadata/v1/instance/service-accounts/" <> service_account <> "/token"

    with {:ok, body} <- HttpClient.get_json(url, [{"Metadata-Flavor", "Google"}]) do
      TokenResponse.parse(body, DatabaseAuth.now(auth))
    end
  end

  def fetch(_auth, _connection), do: {:error, "GCP metadata endpoint is not configured"}
end
