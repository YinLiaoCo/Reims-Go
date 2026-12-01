
drop_helper() {
    osascript -l JavaScript "$APP_DIR/drop-resolve.js" "$@"
}

place_drop_unique() (
    target_dir=$1 base=$2 part_file=$3
    stem=$base ext=
    case "$base" in
        ?*.*) stem=${base%.*}; ext=.${base##*.} ;;
    esac
    n=0
    while [ "$n" -le 999 ]; do
        candidate=$base
        if [ "$n" -gt 0 ]; then candidate="$stem ($n)$ext"; fi
        dest="$target_dir/$candidate"
        if [ ! -e "$dest" ] && [ ! -L "$dest" ]; then
            if ln "$part_file" "$dest" 2>/dev/null; then
                rm -f "$part_file" || return 1
                printf '%s\n' "$candidate"
                return 0
            fi
            if [ ! -e "$dest" ] && [ ! -L "$dest" ]; then
                mv -n "$part_file" "$dest" 2>/dev/null || :
                if [ ! -e "$part_file" ] && [ -f "$dest" ]; then
                    printf '%s\n' "$candidate"
                    return 0
                fi
                [ -e "$dest" ] || [ -L "$dest" ] || return 1
            fi
        fi
        n=$((n + 1))
    done
    return 1
)

alloc_drop_dir() (
    n=0
    while [ "$n" -le 999 ]; do
        cand=$2
        if [ "$n" -gt 0 ]; then cand="$2 ($n)"; fi
        if mkdir "$1/$cand" 2>/dev/null; then printf '%s\n' "$cand"; return 0; fi
        [ -e "$1/$cand" ] || [ -L "$1/$cand" ] || return 1
        n=$((n + 1))
    done
    return 1
)

process_drop_event() (
    parsed=$(drop_helper parse-event "$1") || return 1
    exec 3<<EOF
$parsed
EOF
    tab=$(printf '\t')
    IFS="$tab" read -r drop_id display_index norm_x norm_y in_image <&3 || return 1
    case "$drop_id" in ''|*[!A-Za-z0-9_-]*) return 1 ;; esac
    target=$(drop_helper resolve "$display_index" "$norm_x" "$norm_y" "$in_image") || target=
    IFS="$tab" read -r kind label target_dir <<EOF
$target
EOF
    set --
    status=fallback_share error=
    case "$kind" in
        desktop|finder_folder|finder_window)
            if [ -d "$target_dir" ] && [ -w "$target_dir" ]; then
                dirmap="$TMP_DIR/drop_dirmap.$$"
                (umask 077; set -C; : > "$dirmap") || return 1
                trap 'rm -f "$dirmap"' 0
                while IFS="$tab" read -r src_item dst_item <&3; do
                    [ -n "$dst_item" ] || dst_item=$src_item
                    case "/$src_item/$dst_item/" in *//*|*/./*|*/../*|*'\'*) error='Invalid item name'; break ;; esac
                    dest_dir=$target_dir base=$dst_item mapped=
                    case "$dst_item" in
                        */*)
                            src_top=${src_item%%/*} top=${dst_item%%/*} rest=${dst_item#*/}
                            while IFS= read -r key && IFS= read -r value; do
                                if [ "$key" = "$src_top" ]; then mapped=$value; break; fi
                            done < "$dirmap"
                            if [ -z "$mapped" ]; then
                                mapped=$(alloc_drop_dir "$target_dir" "$top") || { error='Cannot create folder'; break; }
                                printf '%s\n%s\n' "$src_top" "$mapped" >> "$dirmap" || { error='Cannot record folder'; break; }
                            fi
                            dest_dir="$target_dir/$mapped"
                            while :; do
                                if [ -L "$dest_dir" ]; then error='Invalid folder'; break; fi
                                case "$rest" in
                                    */*) dest_dir="$dest_dir/${rest%%/*}"; rest=${rest#*/} ;;
                                    *) break ;;
                                esac
                                mkdir "$dest_dir" 2>/dev/null || [ -d "$dest_dir" ] || { error='Cannot create subfolder'; break; }
                            done
                            [ -z "$error" ] || break
                            base=$rest ;;
                    esac
                    part_file="$dest_dir/.reims-drop.$drop_id.$$.part"
                    if ! (umask 077; set -C; : > "$part_file") 2>/dev/null; then
                        error='Cannot create temporary file'
                        break
                    fi
                    if ! curl -fsS --max-time 120 -H "Authorization: Bearer $REIMS_TOKEN" \
                        -o "$part_file" "$REIMS_HOST_URL/v1/file?path=$(urlencode "$src_item")"; then
                        error='Download failed'
                    elif placed=$(place_drop_unique "$dest_dir" "$base" "$part_file"); then
                        placed=${mapped:-$placed}
                        seen=false
                        for existing do
                            if [ "$existing" = "$placed" ]; then seen=true; break; fi
                        done
                        if [ "$seen" = false ]; then set -- "$@" "$placed"; fi
                    else
                        error='Placement failed'
                    fi
                    if [ -n "$error" ]; then rm -f "$part_file"; break; fi
                done
                if [ "$#" -gt 0 ]; then
                    if [ -n "$error" ]; then
                        status=failed
                    else
                        status=placed
                        if [ "$mount_mode" != webdav ]; then
                            while IFS= read -r line; do
                                src_item=${line%%"$tab"*}
                                [ ! -f "$SHARE_SYNC/$src_item" ] || rm -f "$SHARE_SYNC/$src_item"
                            done <<EOF
${parsed#*'
'}
EOF
                        fi
                    fi
                elif [ -z "$error" ]; then
                    error='No valid items'
                fi
            fi ;;
    esac
    if [ "$status" = fallback_share ]; then kind=share; label=ReimsShare; fi
    ack=$(drop_helper encode-ack "$drop_id" "$status" "$kind" "$label" "$error" "$@") || return 1
    curl -fsS -m 10 -H "Authorization: Bearer $REIMS_TOKEN" -H 'Content-Type: application/json' \
        --data-binary "$ack" "$REIMS_HOST_URL/v1/drop-events/ack" >/dev/null
)

drop_events_loop() {
    ev_file="$TMP_DIR/drop_event"
    while :; do
        load_conf
        if [ -z "$REIMS_HOST_URL" ] || [ -z "$REIMS_TOKEN" ]; then sleep 2; continue; fi
        code=$(curl -sS -m 30 -o "$ev_file" -w '%{http_code}' -H "Authorization: Bearer $REIMS_TOKEN" \
            "$REIMS_HOST_URL/v1/drop-events?wait=25") || code=000
        case "$code" in
            200)
                mount_mode=sync
                if is_reims_dav_mounted "$SHARE_MOUNT" "/dav/$(urlencode "$REIMS_VM")/"; then
                    mount_mode=webdav
                fi
                process_drop_event "$ev_file" || sleep 1 ;;
            204) ;;
            *) sleep 1 ;;
        esac
    done
}
