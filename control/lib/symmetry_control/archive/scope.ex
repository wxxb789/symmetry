defmodule SymmetryControl.Archive.Scope do
  @moduledoc """
  Resolves the team/project boundary for every archive read and write.

  A credential only ever yields its owning user's team. Client-supplied
  `project_id` and `repository_slug` are intersected with that team; anything
  outside it is treated as not found rather than leaked.
  """

  import Ecto.Query

  alias SymmetryControl.Archive.Project
  alias SymmetryControl.Archive.Repository
  alias SymmetryControl.Repo

  @spec team_id(term()) :: {:ok, binary()} | {:error, :forbidden}
  def team_id(%{user: %{team_id: team_id}}) when is_binary(team_id), do: {:ok, team_id}
  def team_id(_credential), do: {:error, :forbidden}

  @spec project_ids(binary()) :: [binary()]
  def project_ids(team_id) do
    Repo.all(from p in Project, where: p.team_id == ^team_id, select: p.id)
  end

  @spec resolve_project(binary(), binary() | nil, binary() | nil) ::
          {:ok, %{project_id: binary(), repository_id: binary() | nil}} | {:error, :project_unresolved}
  def resolve_project(team_id, project_id, repository_slug) do
    cond do
      is_binary(project_id) and project_id != "" ->
        case Repo.one(from p in Project, where: p.id == ^project_id and p.team_id == ^team_id, select: p.id) do
          nil -> {:error, :project_unresolved}
          id -> {:ok, %{project_id: id, repository_id: nil}}
        end

      is_binary(repository_slug) and repository_slug != "" ->
        repository_for(team_id, repository_slug)

      true ->
        case Repo.all(from p in Project, where: p.team_id == ^team_id, order_by: [asc: p.inserted_at], limit: 2) do
          [%{id: id}] -> {:ok, %{project_id: id, repository_id: nil}}
          _ -> {:error, :project_unresolved}
        end
    end
  end

  @spec repository_for(binary(), binary()) ::
          {:ok, %{project_id: binary(), repository_id: binary()}} | {:error, :project_unresolved}
  def repository_for(team_id, slug) do
    trimmed = String.trim(slug)

    found =
      Repo.one(
        from r in Repository,
          join: p in Project,
          on: p.id == r.project_id,
          where:
            p.team_id == ^team_id and
              (r.full_name == ^trimmed or like(r.full_name, ^"%/#{escape_like(trimmed)}")),
          order_by: [asc: r.full_name],
          limit: 1,
          select: %{project_id: p.id, repository_id: r.id}
      )

    case found do
      nil -> {:error, :project_unresolved}
      result -> {:ok, result}
    end
  end

  @spec project_for_repository(binary(), binary()) :: binary() | nil
  def project_for_repository(team_id, repository_id) do
    Repo.one(
      from r in Repository,
        join: p in Project,
        on: p.id == r.project_id,
        where: r.id == ^repository_id and p.team_id == ^team_id,
        select: p.id
    )
  end

  defp escape_like(value) do
    value
    |> String.replace("\\", "\\\\")
    |> String.replace("%", "\\%")
    |> String.replace("_", "\\_")
  end
end
