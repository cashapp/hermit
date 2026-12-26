# Hermit {{.Shell}} activation script

export HERMIT_ENV={{ .Root | Quote }}

if [ -n "${ACTIVE_HERMIT+_}" ]; then
  if [ "$ACTIVE_HERMIT" = "$HERMIT_ENV" ]; then
    echo "This Hermit environment has already been activated. Skipping" >&2
    return 0
  elif type deactivate-hermit &>/dev/null; then
    export HERMIT_CURRENT_ENV="${HERMIT_ENV}"
    export HERMIT_ENV="${ACTIVE_HERMIT}"
    deactivate-hermit
    export HERMIT_ENV="${HERMIT_CURRENT_ENV}"
    unset HERMIT_CURRENT_ENV
  else
    eval "$("${ACTIVE_HERMIT}/bin/hermit" env --deactivate-from-ops="${HERMIT_ENV_OPS}")"
  fi
fi

{{ range $ENV_NAME, $ENV_VALUE := .Env }}
export {{ $ENV_NAME }}={{ $ENV_VALUE | Quote }}
{{ end }}

_hermit_deactivate() {
  echo "Hermit environment $("${HERMIT_ENV}/bin/hermit" env HERMIT_ENV) deactivated"
  eval "$("${ACTIVE_HERMIT}/bin/hermit" env --deactivate-from-ops="${HERMIT_ENV_OPS}")"
  unset -f deactivate-hermit >/dev/null 2>&1
  unset -f update_hermit_env >/dev/null 2>&1
  unset ACTIVE_HERMIT
  unset HERMIT_ENV_OPS

  hash -r 2>/dev/null

{{- if .Bash }}
  unset PROMPT_COMMAND >/dev/null 2>&1
  if test -n "${_HERMIT_OLD_PROMPT_COMMAND+_}"; then PROMPT_COMMAND="${_HERMIT_OLD_PROMPT_COMMAND}"; unset _HERMIT_OLD_PROMPT_COMMAND; fi
{{- end}}

{{- if .Zsh }}
  precmd_functions=(${precmd_functions:#(update_hermit_env|update_hermit_ps1|reassert_hermit_env)})
{{- end}}

{{- if ne .Prompt "none"}}
  if test -n "${_HERMIT_OLD_PS1+_}"; then PS1="${_HERMIT_OLD_PS1}"; unset _HERMIT_OLD_PS1; fi
{{- end}}

  if type hermit_on_deactivate >/dev/null 2>&1; then hermit_on_deactivate; fi
}

deactivate-hermit() {
  export DEACTIVATED_HERMIT="$HERMIT_ENV"
  _hermit_deactivate
}


unset DEACTIVATED_HERMIT
export ACTIVE_HERMIT="${HERMIT_ENV}"
export HERMIT_ENV_OPS="$("${HERMIT_ENV}/bin/hermit" env --ops)"
# Package changes add or remove entries in bin/, changing its mtime, but edits
# to hermit.hcl rewrite an existing file, so check both. hermit.hcl is optional.
export HERMIT_BIN_CHANGE="$(/bin/date -r "${HERMIT_ENV}/bin" +"%s"):$(/bin/date -r "${HERMIT_ENV}/bin/hermit.hcl" +"%s" 2>/dev/null || :)"

{{- if ne .Prompt "none" }}
if test -n "${PS1+_}"; then
  {{- if .Zsh }}
  # In zsh, defer the Hermit prompt prefix until precmd so we compose with the
  # user's final PS1 even when Hermit hooks are installed before their prompt
  # setup (for example from /etc/zshrc).
  precmd_functions+=( update_hermit_ps1 )
  update_hermit_ps1 () {
    if [[ ! -v _HERMIT_OLD_PS1 ]]; then
      typeset -g +x _HERMIT_OLD_PS1="${PS1}"
      PS1="{{if eq .Prompt "env"}}{{ .EnvName }}{{end}}🐚 ${PS1}"
    fi
  }
  {{- end}}

  {{- if .Bash }}
  export _HERMIT_OLD_PS1="${PS1}";
  PS1="{{if eq .Prompt "env"}}{{ .EnvName }}{{end}}🐚 ${PS1}"
  {{- end}}
fi
{{- end}}

update_hermit_env() {
  local CURRENT
  CURRENT="$(/bin/date -r "${HERMIT_ENV}/bin" +"%s"):$(/bin/date -r "${HERMIT_ENV}/bin/hermit.hcl" +"%s" 2>/dev/null || :)"
  test "$CURRENT" = "$HERMIT_BIN_CHANGE" && return 0
  local CUR_HERMIT="${HERMIT_ENV}/bin/hermit"
  eval "$("${ACTIVE_HERMIT}/bin/hermit" env --deactivate-from-ops="${HERMIT_ENV_OPS}")"
  eval "$("${CUR_HERMIT}" env --activate)"
  export HERMIT_ENV_OPS="$("${HERMIT_ENV}/bin/hermit" env --ops)"
  export HERMIT_BIN_CHANGE="${CURRENT}"
}

{{- if .Bash }}
# Save $? first and set it again last, so the rest of PROMPT_COMMAND sees the
# status of the user's last command. "&& :" keeps that status from triggering
# set -e or an ERR trap. The first entry has to be a plain command, because
# bash-preexec takes a first command that it cannot find here for user input.
if test -n "${PROMPT_COMMAND+_}"; then
  _HERMIT_OLD_PROMPT_COMMAND="${PROMPT_COMMAND}"
  PROMPT_COMMAND="_HERMIT_STATUS=\$?; update_hermit_env; (builtin exit \$_HERMIT_STATUS) && :; $PROMPT_COMMAND"
else
  PROMPT_COMMAND="_HERMIT_STATUS=\$?; update_hermit_env; (builtin exit \$_HERMIT_STATUS) && :"
fi
{{- end}}

{{- if .Zsh }}
precmd_functions+=(update_hermit_env)

# Hermit may activate before startup files (eg. from /etc/zshrc) that override
# the environment, so re-assert it once at the first prompt.
precmd_functions+=(reassert_hermit_env)
reassert_hermit_env() {
  precmd_functions=(${precmd_functions:#reassert_hermit_env})
  eval "$("${ACTIVE_HERMIT}/bin/hermit" env --reassert-from-ops="${HERMIT_ENV_OPS}")"
}
{{- end}}

if type hermit_on_activate >/dev/null 2>&1; then hermit_on_activate; fi
