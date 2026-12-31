defmodule SymmetryControl.DatabaseAuthAwsTest do
  @moduledoc "RDS IAM tokens. async: false: mutates the AWS_* process environment."
  use ExUnit.Case, async: false

  alias SymmetryControl.DatabaseAuth
  alias SymmetryControl.DatabaseAuth.Aws
  alias SymmetryControl.DatabaseAuth.AwsSigV4

  @secret "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
  @env ["AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"]
  @connection [hostname: "db.rds.amazonaws.com", port: 5432, username: "symmetry"]

  setup do
    previous = Enum.map(@env, &{&1, System.get_env(&1)})
    Enum.each(@env, &System.delete_env/1)

    on_exit(fn ->
      Enum.each(previous, fn
        {name, nil} -> System.delete_env(name)
        {name, value} -> System.put_env(name, value)
      end)
    end)
  end

  defp auth(overrides \\ %{}) do
    Map.merge(
      %{provider: :aws, region: "us-east-1", access_key_id: "AKIAEXAMPLE", secret_access_key: @secret},
      Map.new(overrides)
    )
  end

  defp at(auth, datetime) do
    now = DateTime.to_unix(datetime, :millisecond)
    Map.put(auth, :clock, fn -> now end)
  end

  test "SigV4 presigning matches the documented AWS S3 example" do
    query =
      AwsSigV4.presign(%{
        host: "examplebucket.s3.amazonaws.com",
        path: "/test.txt",
        query: [],
        service: "s3",
        region: "us-east-1",
        access_key_id: "AKIAIOSFODNN7EXAMPLE",
        secret_access_key: @secret,
        session_token: nil,
        datetime: ~U[2013-05-24 00:00:00Z],
        expires: 86_400,
        payload_hash: AwsSigV4.unsigned_payload()
      })

    assert query =~ "X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404"
  end

  # Vector from aws/aws-cli tests/functional/rds/test_generate_db_auth_token.py
  test "the RDS auth token matches the AWS CLI vector" do
    auth = at(auth(access_key_id: "access_key", secret_access_key: "secret_key"), ~U[2016-11-07 17:39:33Z])
    connection = [hostname: "host.us-east-1.amazonaws.com", port: 3306, username: "mySQLUser"]

    assert {:ok, %{token: "host.us-east-1.amazonaws.com:3306/?" <> query}} = Aws.fetch(auth, connection)
    assert query =~ "X-Amz-Signature=87ab58107ef49f1c311a412f98b7f976b0b5152ffb559f0d36c6c9a0c5e0e362"
  end

  test "a token is scheme-less, expires in 900 s and carries the session token but never the secret" do
    auth = at(auth(session_token: "session-token"), ~U[2023-11-14 22:13:20Z])

    assert {:ok, %{token: token, expires_at: 1_700_000_900_000}} = Aws.fetch(auth, @connection)
    assert String.starts_with?(token, "db.rds.amazonaws.com:5432/?Action=connect&DBUser=symmetry&")
    assert token =~ "X-Amz-Expires=900"
    assert token =~ "X-Amz-Security-Token=session-token"
    refute token =~ @secret
  end

  test "missing credentials or a missing host or port fail without naming the secret" do
    assert {:error, message} = Aws.fetch(auth(access_key_id: "", secret_access_key: ""), @connection)
    assert message =~ "AWS_ACCESS_KEY_ID"

    for connection <- [Keyword.delete(@connection, :hostname), Keyword.put(@connection, :port, nil)] do
      assert {:error, message} = Aws.fetch(auth(), connection)
      refute message =~ @secret
    end
  end

  test "cached tokens are scoped to the endpoint and user" do
    auth = at(auth(), DateTime.utc_now())

    for {key, value, prefix} <- [
          {:hostname, "a.rds", "a.rds:5432/"},
          {:hostname, "b.rds", "b.rds:5432/"},
          {:port, 6432, "db.rds.amazonaws.com:6432/"},
          {:username, "other", "db.rds.amazonaws.com:5432/?Action=connect&DBUser=other&"}
        ] do
      assert {:ok, token} = DatabaseAuth.token(:aws, auth, Keyword.put(@connection, key, value))
      assert String.starts_with?(token, prefix), token
    end
  end

  test "rotating the environment credentials invalidates the cached token" do
    auth = at(auth(access_key_id: "", secret_access_key: ""), DateTime.utc_now())

    for key <- ["AKIAONE", "AKIATWO"] do
      System.put_env("AWS_ACCESS_KEY_ID", key)
      System.put_env("AWS_SECRET_ACCESS_KEY", "secret-" <> key)
      assert {:ok, token} = DatabaseAuth.token(:aws, auth, @connection)
      assert token =~ key
    end
  end
end
