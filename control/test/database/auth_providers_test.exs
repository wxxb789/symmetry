defmodule SymmetryControl.DatabaseAuthProvidersTest do
  @moduledoc "What each credential provider sends, accepts and refuses."
  use ExUnit.Case, async: true

  alias SymmetryControl.DatabaseAuth.Azure
  alias SymmetryControl.DatabaseAuth.Gcp
  alias SymmetryControl.DatabaseAuth.Http
  alias SymmetryControl.DatabaseAuth.TokenFile
  alias SymmetryControl.DatabaseAuth.TokenResponse
  alias SymmetryControl.TokenServer

  @resource "https://ossrdbms-aad.database.windows.net"

  # Records raw request headers, which `TokenServer` folds into a map.
  defmodule RawHeaders do
    @moduledoc false
    @behaviour Plug

    @impl true
    def init(owner), do: owner

    @impl true
    def call(conn, owner) do
      send(owner, {:headers, conn.req_headers})
      Plug.Conn.send_resp(conn, 200, ~s({"access_token":"t"}))
    end
  end

  defp tmp_file(contents) do
    path = Path.join(System.tmp_dir!(), "db-secret-#{System.unique_integer([:positive])}")
    File.write!(path, contents)
    on_exit(fn -> File.rm(path) end)
    path
  end

  defp jwt(exp) do
    Enum.map_join([%{"alg" => "none"}, %{"exp" => exp}], ".", &Base.url_encode64(Jason.encode!(&1), padding: false)) <>
      ".signature"
  end

  defp at(auth, now), do: Map.put(auth, :clock, fn -> now end)

  test "the token file is re-read on every fetch and a JWT carries its own expiry" do
    path = tmp_file("first-token\n")
    auth = %{provider: :token_file, path: path}
    assert TokenFile.fetch(auth, []) == {:ok, %{token: "first-token", expires_at: nil}}

    File.write!(path, jwt(2_000))
    assert TokenFile.fetch(auth, []) == {:ok, %{token: jwt(2_000), expires_at: 2_000_000}}

    File.write!(path, "  \n")
    assert TokenFile.fetch(auth, []) == {:error, "database token file is empty"}
    assert TokenFile.fetch(%{auth | path: path <> ".absent"}, []) == {:error, "database token file is unreadable"}
  end

  test "token responses take a relative or an absolute expiry" do
    accepted = [
      {%{"expires_in" => 60}, 61_000},
      {%{"expires_in" => "60"}, 61_000},
      {%{"expires_on" => 90}, 90_000},
      {%{"expires_on" => "90"}, 90_000},
      {%{}, nil}
    ]

    for {fields, expires_at} <- accepted do
      body = Map.put(fields, "access_token", "tok")
      assert TokenResponse.parse(body, 1_000) == {:ok, %{token: "tok", expires_at: expires_at}}, inspect(fields)
    end

    refused = [
      {%{}, "has no bearer token"},
      {%{"access_token" => ""}, "has no bearer token"},
      {%{"access_token" => "tok", "expires_in" => "soon"}, "expires_in is not a positive integer"},
      {%{"access_token" => "tok", "expires_in" => 0}, "expires_in is not a positive integer"},
      {%{"access_token" => "tok", "expires_on" => "never"}, "expires_on is not a positive integer"},
      {%{"access_token" => "tok", "expires_on" => -1}, "expires_on is not a positive integer"}
    ]

    for {body, reason} <- refused do
      assert TokenResponse.parse(body, 1_000) == {:error, "token endpoint " <> suffix(reason)}, inspect(body)
    end
  end

  defp suffix("has " <> _ = reason), do: "response " <> reason
  defp suffix(reason), do: reason

  test "non-200 responses fail without the body, and redirects are not followed" do
    failing = TokenServer.start!(status: 500)
    assert Http.fetch(%{url: failing.url}, []) == {:error, "token endpoint returned HTTP 500"}

    target = TokenServer.start!()
    redirecting = TokenServer.start!(redirect_to: target.url)
    assert Http.fetch(%{url: redirecting.url}, []) == {:error, "token endpoint returned HTTP 302"}
    assert TokenServer.requests(target) == []
  end

  test "Azure managed identity asks IMDS, naming the client only when one is assigned" do
    server = TokenServer.start!(token: "mi-token", expires_in: 120)
    auth = at(%{federated_token_file: nil, imds_url: server.url <> "/", client_id: "client-id"}, 0)

    assert Azure.fetch(auth, []) == {:ok, %{token: "mi-token", expires_at: 120_000}}
    assert {:ok, _} = Azure.fetch(%{auth | client_id: nil}, [])

    assert [assigned, system] = TokenServer.requests(server)
    assert assigned.path == "/metadata/identity/oauth2/token"
    assert assigned.headers["metadata"] == "true"
    base = %{"api-version" => "2018-02-01", "resource" => @resource}
    assert URI.decode_query(assigned.query) == Map.put(base, "client_id", "client-id")
    assert URI.decode_query(system.query) == base
  end

  test "Azure workload identity posts a client assertion" do
    server = TokenServer.start!(token: "wi-token")

    auth = %{
      federated_token_file: tmp_file("assertion-token\n"),
      tenant_id: "tenant-id",
      client_id: "client-id",
      authority_url: server.url
    }

    assert {:ok, %{token: "wi-token"}} = Azure.fetch(auth, [])
    assert [%{method: "POST", path: "/tenant-id/oauth2/v2.0/token", body: body}] = TokenServer.requests(server)

    assert URI.decode_query(body) == %{
             "client_id" => "client-id",
             "scope" => @resource <> "/.default",
             "grant_type" => "client_credentials",
             "client_assertion_type" => "urn:ietf:params:oauth:client-assertion-type:jwt-bearer",
             "client_assertion" => "assertion-token"
           }

    raw = start_supervised!({Bandit, plug: {RawHeaders, self()}, port: 0, ip: {127, 0, 0, 1}, startup_log: false})
    {:ok, {_, port}} = ThousandIsland.listener_info(raw)
    assert {:ok, _} = Azure.fetch(%{auth | authority_url: "http://127.0.0.1:#{port}"}, [])
    assert_received {:headers, headers}
    assert [{_, "application/x-www-form-urlencoded"}] = Enum.filter(headers, &match?({"content-type", _}, &1))

    assert Azure.fetch(%{auth | federated_token_file: "/nonexistent"}, []) ==
             {:error, "Azure federated token file is unreadable"}

    assert Azure.fetch(%{auth | tenant_id: "a/../b"}, []) ==
             {:error, "Azure tenant id contains unsupported characters"}
  end

  test "GCP asks the service account token path with the metadata flavor" do
    server = TokenServer.start!(token: "gcp-token", expires_in: 30)
    auth = at(%{metadata_url: server.url, service_account: "default"}, 0)

    assert Gcp.fetch(auth, []) == {:ok, %{token: "gcp-token", expires_at: 30_000}}
    assert [request] = TokenServer.requests(server)
    assert request.path == "/computeMetadata/v1/instance/service-accounts/default/token"
    assert request.headers["metadata-flavor"] == "Google"
  end
end
