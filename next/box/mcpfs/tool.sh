# The generator supplies command[], empty_ok and field_type.
usage_error() {
    printf '%s\n' "$1" 'Run this tool with --help for usage.' >&2
    exit 2
}

fields=()
input=()
pretty=
local_flags=yes
while (( $# )); do
    arg=$1
    shift
    if [[ $local_flags == yes ]]; then
        case $arg in
            --help)
                {
                    IFS= read -r line
                    while IFS= read -r line && [[ $line == '# '* ]]; do
                        printf '%s\n' "${line:2}"
                    done
                } < "${BASH_SOURCE[0]}"
                exit ;;
            --help=*) usage_error '--help takes no value.' ;;
            --) local_flags=no; continue ;;
            --pretty|--pretty=*)
                [[ -z $pretty ]] || usage_error 'Duplicate option --pretty.'
                pretty=true
                if [[ $arg == *=* ]]; then
                    pretty=${arg#*=}
                elif [[ ${1-} == true || ${1-} == false ]]; then
                    pretty=$1
                    shift
                fi
                [[ $pretty == true || $pretty == false ]] || usage_error '--pretty expects true or false.'
                continue ;;
        esac
    fi
    if [[ $arg != --* ]]; then
        (( ${#input[@]} + ${#fields[@]} == 0 )) || usage_error 'Pass one JSON object or named options.'
        input=("$arg")
        continue
    fi
    (( ${#input[@]} == 0 )) || usage_error 'Pass one JSON object or named options.'
    name=${arg#--}
    name=${name%%=*}
    [[ -n $name ]] || usage_error 'Expected an option name.'
    hint=
    field_type "$name"
    [[ $hint != json-only ]] || usage_error "Cannot infer the type of --$name. Pass a JSON object instead."
    if [[ $arg == *=* ]]; then
        value=${arg#*=}
    elif [[ "|$hint|" == *'|boolean|'* && ( $# == 0 || $1 == --* ) ]]; then
        value=true
    else
        if (( ! $# )) || [[ $1 == --* ]]; then
            usage_error "--$name needs a value. Use --$name=VALUE for values starting with --."
        fi
        value=$1
        shift
    fi
    fields+=("$name" "$hint" "$value")
done

if [[ $pretty == true ]]; then command+=(--pretty); fi
if (( ${#fields[@]} )); then
    input=(--fields "${fields[@]}")
elif (( ! ${#input[@]} )); then
    input=(-)
    if [[ ${empty_ok-} == yes ]]; then
        if [[ -t 0 ]]; then input=('{}'); else input=(--stdin-or-empty); fi
    elif [[ -t 0 ]]; then
        printf '%s\n' 'Enter a JSON object and press Ctrl-D. Use {} for a call with no arguments.' >&2
    fi
fi
exec "${command[@]}" "${input[@]}"
