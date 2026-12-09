defmodule SymmetryControl.Accounts.Credential do
  @moduledoc """
  Authenticated credential facts shared by HTTP, WebSocket, MCP, and run calls.

  `record` retains the durable row so callers can reach scopes or parents without
  a second query; it is never serialized to a client.
  """

  alias SymmetryControl.Accounts.Instance
  alias SymmetryControl.Accounts.RecallToken
  alias SymmetryControl.Accounts.User
  alias SymmetryControl.Accounts.UserSession

  @type kind :: :user_session | :instance_token | :run_token | :recall_mcp_token

  @type t :: %__MODULE__{
          kind: kind(),
          id: Ecto.UUID.t(),
          user_id: Ecto.UUID.t(),
          instance_id: Ecto.UUID.t() | nil,
          raw_token: String.t() | nil,
          expires_at: DateTime.t() | nil,
          group_verified_at: DateTime.t() | nil,
          user: User.t() | nil,
          record: term()
        }

  defstruct [:kind, :id, :user_id, :instance_id, :raw_token, :expires_at, :group_verified_at, :user, :record]

  def session(%UserSession{} = session, %User{} = user, raw_token) do
    %__MODULE__{
      kind: :user_session,
      id: session.id,
      user_id: user.id,
      raw_token: raw_token,
      expires_at: session.expires_at,
      group_verified_at: user.group_verified_at,
      user: user,
      record: session
    }
  end

  def instance(%Instance{} = instance, %User{} = user) do
    %__MODULE__{
      kind: :instance_token,
      id: instance.id,
      user_id: user.id,
      instance_id: instance.id,
      expires_at: instance.token_expires_at,
      group_verified_at: instance.group_verified_at || user.group_verified_at,
      user: user,
      record: instance
    }
  end

  def recall(%RecallToken{} = token, %User{} = user) do
    %__MODULE__{
      kind: :recall_mcp_token,
      id: token.id,
      user_id: user.id,
      instance_id: token.parent_instance_id,
      expires_at: token.expires_at,
      group_verified_at: user.group_verified_at,
      user: user,
      record: token
    }
  end

  @spec privileged?(t()) :: boolean()
  def privileged?(%__MODULE__{kind: kind}), do: kind in [:user_session, :instance_token]
end
