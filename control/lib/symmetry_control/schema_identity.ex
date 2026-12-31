defmodule SymmetryControl.SchemaIdentity do
  @moduledoc """
  Fails closed on a database built from another baseline (ADR 0006).

  The baseline migrations are edited in place, so `schema_migrations` cannot tell two
  baselines apart. The first one records a hash of all migration sources, taken when this
  release was compiled, and Control compares it with its own.
  """

  @pattern Path.expand("../../priv/repo/migrations/*.exs", __DIR__)
  @sources @pattern |> Path.wildcard() |> Enum.sort()

  for source <- @sources do
    @external_resource source
  end

  @fingerprint :sha256 |> :crypto.hash(Enum.map(@sources, &File.read!/1)) |> Base.encode16(case: :lower)

  @doc false
  def __mix_recompile__?, do: Enum.sort(Path.wildcard(@pattern)) != @sources

  def fingerprint, do: @fingerprint

  def message do
    "the database schema does not match this release: drop and re-create the database; " <>
      "pre-1.0 schemas are not upgraded (ADR 0006)"
  end

  @doc "`:empty` means no migration has run yet."
  @spec check(module(), keyword()) :: :ok | :empty | {:error, :stale_schema | term()}
  def check(repo, opts \\ []) do
    case repo.query("SELECT fingerprint FROM schema_identity", [], opts) do
      {:ok, %{rows: [[@fingerprint]]}} -> :ok
      {:ok, _other} -> {:error, :stale_schema}
      {:error, %{postgres: %{code: :undefined_table}}} -> unidentified(repo, opts)
      {:error, reason} -> {:error, reason}
    end
  end

  defp unidentified(repo, opts) do
    case repo.query("SELECT count(*) FROM schema_migrations", [], opts) do
      {:ok, %{rows: [[0]]}} -> :empty
      {:ok, _applied} -> {:error, :stale_schema}
      {:error, %{postgres: %{code: :undefined_table}}} -> :empty
      {:error, reason} -> {:error, reason}
    end
  end
end
