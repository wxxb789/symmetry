defmodule SymmetryControl.DatabaseAuth.Azure do
  @moduledoc false
  @behaviour SymmetryControl.DatabaseAuth.Provider

  alias SymmetryControl.DatabaseAuth
  alias SymmetryControl.DatabaseAuth.HttpClient
  alias SymmetryControl.DatabaseAuth.TokenResponse

  @resource "https://ossrdbms-aad.database.windows.net"
  @client_assertion_type "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"

  @impl true
  def fetch(%{federated_token_file: file} = auth, _connection) when is_binary(file) and file != "" do
    workload_identity(auth)
  end

  def fetch(auth, _connection) do
    managed_identity(auth)
  end

  defp workload_identity(%{federated_token_file: file, tenant_id: tenant_id, client_id: client_id} = auth)
       when is_binary(file) and is_binary(tenant_id) and is_binary(client_id) do
    with :ok <- validate_tenant(tenant_id),
         {:ok, assertion} when is_binary(assertion) <- read_assertion(file),
         {:ok, body} <-
           HttpClient.post_form_json(
             token_url(auth),
             [
               {"client_id", client_id},
               {"scope", @resource <> "/.default"},
               {"grant_type", "client_credentials"},
               {"client_assertion_type", @client_assertion_type},
               {"client_assertion", assertion}
             ],
             []
           ) do
      TokenResponse.parse(body, DatabaseAuth.now(auth))
    end
  end

  defp managed_identity(%{imds_url: imds_url} = auth) when is_binary(imds_url) do
    query_params =
      [
        {"api-version", "2018-02-01"},
        {"resource", @resource}
      ] ++
        case Map.get(auth, :client_id) do
          client_id when is_binary(client_id) and client_id != "" -> [{"client_id", client_id}]
          _other -> []
        end

    url =
      String.trim_trailing(imds_url, "/") <>
        "/metadata/identity/oauth2/token?" <> URI.encode_query(query_params)

    with {:ok, body} <- HttpClient.get_json(url, [{"Metadata", "true"}]) do
      TokenResponse.parse(body, DatabaseAuth.now(auth))
    end
  end

  defp managed_identity(_auth), do: {:error, "Azure managed identity endpoint is not configured"}

  defp token_url(%{authority_url: authority_url, tenant_id: tenant_id})
       when is_binary(authority_url) and is_binary(tenant_id) do
    String.trim_trailing(authority_url, "/") <> "/" <> tenant_id <> "/oauth2/v2.0/token"
  end

  defp validate_tenant(tenant_id) do
    if Regex.match?(~r/^[A-Za-z0-9._-]+$/, tenant_id) do
      :ok
    else
      {:error, "Azure tenant id contains unsupported characters"}
    end
  end

  @spec read_assertion(binary()) :: {:ok, binary()} | {:error, String.t()}
  defp read_assertion(path) do
    case File.read(path) do
      {:ok, assertion} ->
        case String.trim(assertion) do
          "" -> {:error, "Azure federated token file is empty"}
          value -> {:ok, value}
        end

      {:error, _reason} ->
        {:error, "Azure federated token file is unreadable"}
    end
  end
end
