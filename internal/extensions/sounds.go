package extensions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"

	"github.com/EchoPBX/echopbx-gateway/internal/dialplan"
	"github.com/EchoPBX/echopbx-gateway/internal/sounds"
)

// Sound is a stored prompt or music track, without its audio.
type Sound struct {
	ID, Name, Kind, CollectionID, SHA256 string
	Bytes, Millis, TenantNumber          int
}

// Collection is a music-on-hold collection and how many tracks it has.
type Collection struct {
	ID, Name                  string
	Key, Tracks, TenantNumber int
}

var ErrSoundQuota = errors.New("sound quota exceeded")

// soundColumns is for queries that alias sounds as s and tenants as t.
const soundColumns = `s.id::text,s.name,s.kind,COALESCE(s.collection_id::text,''),s.sha256,s.bytes,s.millis,t.number`

// collectionColumns is for queries that alias music_collections as c and tenants
// as t.
const collectionColumns = `c.id::text,c.name,c.key,(SELECT count(*) FROM sounds s WHERE s.collection_id=c.id),t.number`

func scanSound(row interface{ Scan(...any) error }) (Sound, error) {
	var s Sound
	err := row.Scan(&s.ID, &s.Name, &s.Kind, &s.CollectionID, &s.SHA256, &s.Bytes, &s.Millis, &s.TenantNumber)
	return s, err
}

func scanCollection(row interface{ Scan(...any) error }) (Collection, error) {
	var c Collection
	err := row.Scan(&c.ID, &c.Name, &c.Key, &c.Tracks, &c.TenantNumber)
	return c, err
}

// ListSounds lists the tenant's prompts and tracks by name.
func (r *Repository) ListSounds(ctx context.Context, tenantID string) ([]Sound, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+soundColumns+` FROM sounds s JOIN tenants t ON t.id=s.tenant_id WHERE s.tenant_id=$1::uuid ORDER BY s.name,s.id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Sound, 0)
	for rows.Next() {
		s, err := scanSound(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// soundTx locks the tenant, so that two uploads cannot both fit in what is left
// of the quota, and refuses size bytes that would not. The sound replaced, if
// any, does not count.
func (r *Repository) soundTx(ctx context.Context, tenantID, replaced string, size int) (*sql.Tx, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	var id string
	var used int64
	err = tx.QueryRowContext(ctx, `SELECT id::text FROM tenants WHERE id=$1::uuid FOR NO KEY UPDATE`, tenantID).Scan(&id)
	if err == nil && replaced != "" {
		// A missing sound is reported as such, not as over quota.
		err = tx.QueryRowContext(ctx, `SELECT id::text FROM sounds WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, replaced).Scan(&replaced)
	}
	if err == nil {
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(sum(bytes),0) FROM sounds WHERE tenant_id=$1::uuid AND id::text<>$2`, tenantID, replaced).Scan(&used)
	}
	if err == nil && used+int64(size) > sounds.TenantQuota {
		err = ErrSoundQuota
	}
	if err != nil {
		tx.Rollback()
		return nil, noRowsForBadID(err)
	}
	return tx, nil
}

// commitSound commits the change that row returns.
func commitSound(tx *sql.Tx, row *sql.Row) (Sound, error) {
	s, err := scanSound(row)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return Sound{}, noRowsForBadID(err)
	}
	return s, nil
}

func audioHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// AddSound stores a new sound from its name, kind, collection and length. It
// returns sql.ErrNoRows for a collection that is not the tenant's.
func (r *Repository) AddSound(ctx context.Context, tenantID string, s Sound, data []byte) (Sound, error) {
	tx, err := r.soundTx(ctx, tenantID, "", len(data))
	if err != nil {
		return Sound{}, err
	}
	defer tx.Rollback()
	// Checked before inserting: a taken track name would be reported ahead of the
	// foreign key, telling of another tenant's collection.
	if s.CollectionID != "" {
		var id string
		if err := tx.QueryRowContext(ctx, `SELECT id::text FROM music_collections WHERE tenant_id=$1::uuid AND id=$2::uuid FOR SHARE`, tenantID, s.CollectionID).Scan(&id); err != nil {
			return Sound{}, noRowsForBadID(err)
		}
	}
	return commitSound(tx, tx.QueryRowContext(ctx,
		`WITH s AS (INSERT INTO sounds(tenant_id,name,kind,collection_id,data,sha256,bytes,millis)
		             VALUES($1::uuid,$2,$3,NULLIF($4,'')::uuid,$5,$6,$7,$8) RETURNING *)
		 SELECT `+soundColumns+` FROM s JOIN tenants t ON t.id=s.tenant_id`,
		tenantID, s.Name, s.Kind, s.CollectionID, data, audioHash(data), len(data), s.Millis))
}

// ReplaceSound puts new audio behind a sound, which keeps its ID and name.
func (r *Repository) ReplaceSound(ctx context.Context, tenantID, id string, data []byte, millis int) (Sound, error) {
	tx, err := r.soundTx(ctx, tenantID, id, len(data))
	if err != nil {
		return Sound{}, err
	}
	defer tx.Rollback()
	return commitSound(tx, tx.QueryRowContext(ctx,
		`WITH s AS (UPDATE sounds SET data=$3,sha256=$4,bytes=$5,millis=$6,updated_at=now() WHERE tenant_id=$1::uuid AND id=$2::uuid RETURNING *)
		 SELECT `+soundColumns+` FROM s JOIN tenants t ON t.id=s.tenant_id`,
		tenantID, id, data, audioHash(data), len(data), millis))
}

func (r *Repository) RenameSound(ctx context.Context, tenantID, id, name string) (Sound, error) {
	s, err := scanSound(r.db.QueryRowContext(ctx,
		`WITH s AS (UPDATE sounds SET name=$3,updated_at=now() WHERE tenant_id=$1::uuid AND id=$2::uuid RETURNING *)
		 SELECT `+soundColumns+` FROM s JOIN tenants t ON t.id=s.tenant_id`,
		tenantID, id, name))
	return s, noRowsForBadID(err)
}

func (r *Repository) DeleteSound(ctx context.Context, tenantID, id string) error {
	result, err := r.db.ExecContext(ctx, `DELETE FROM sounds WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, id)
	if err != nil {
		return noRowsForBadID(err)
	}
	return requireRow(result)
}

// SoundData returns the stored WAV of a sound.
func (r *Repository) SoundData(ctx context.Context, tenantID, id string) ([]byte, error) {
	var data []byte
	err := r.db.QueryRowContext(ctx, `SELECT data FROM sounds WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, id).Scan(&data)
	return data, noRowsForBadID(err)
}

// SoundManifest lists the sound files of every tenant, ordered by tenant. A
// collection without tracks has no class. One query reads it all, so that it is
// of a single moment, and an error never comes with part of it: what is not
// listed gets deleted from the Asterisk machine.
func (r *Repository) SoundManifest(ctx context.Context) (sounds.Manifest, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT s.id::text,s.sha256,s.bytes,t.number,c.key
		FROM sounds s JOIN tenants t ON t.id=s.tenant_id LEFT JOIN music_collections c ON c.id=s.collection_id
		ORDER BY t.number,c.key,s.id`)
	if err != nil {
		return sounds.Manifest{}, err
	}
	defer rows.Close()
	out := sounds.Manifest{Prompts: []sounds.File{}, Classes: []sounds.Class{}}
	for rows.Next() {
		var f sounds.File
		var tenant int
		var key sql.NullInt64
		if err := rows.Scan(&f.ID, &f.SHA256, &f.Bytes, &tenant, &key); err != nil {
			return sounds.Manifest{}, err
		}
		if !key.Valid {
			f.Path = sounds.PromptFile(tenant, f.ID)
			out.Prompts = append(out.Prompts, f)
			continue
		}
		name := sounds.ClassName(tenant, int(key.Int64))
		if n := len(out.Classes); n == 0 || out.Classes[n-1].Name != name {
			out.Classes = append(out.Classes, sounds.Class{Name: name})
		}
		f.Path = sounds.TrackFile(tenant, int(key.Int64), f.ID)
		last := &out.Classes[len(out.Classes)-1]
		last.Files = append(last.Files, f)
	}
	if err := rows.Err(); err != nil {
		return sounds.Manifest{}, err
	}
	return out, nil
}

// SoundDataAnyTenant returns the stored WAV of any tenant's sound. Only the
// sync program, which serves them all, may be given it.
func (r *Repository) SoundDataAnyTenant(ctx context.Context, id string) ([]byte, error) {
	var data []byte
	err := r.db.QueryRowContext(ctx, `SELECT data FROM sounds WHERE id=$1::uuid`, id).Scan(&data)
	return data, noRowsForBadID(err)
}

func (r *Repository) ListCollections(ctx context.Context, tenantID string) ([]Collection, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+collectionColumns+` FROM music_collections c JOIN tenants t ON t.id=c.tenant_id WHERE c.tenant_id=$1::uuid ORDER BY c.name,c.id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Collection, 0)
	for rows.Next() {
		c, err := scanCollection(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SaveCollection creates the collection when it has no ID and renames it
// otherwise.
func (r *Repository) SaveCollection(ctx context.Context, tenantID string, c Collection) (Collection, error) {
	write, args := `INSERT INTO music_collections(tenant_id,name) VALUES($1::uuid,$2) RETURNING *`, []any{tenantID, c.Name}
	if c.ID != "" {
		write, args = `UPDATE music_collections SET name=$2 WHERE tenant_id=$1::uuid AND id=$3::uuid RETURNING *`, append(args, c.ID)
	}
	saved, err := scanCollection(r.db.QueryRowContext(ctx, `WITH c AS (`+write+`) SELECT `+collectionColumns+` FROM c JOIN tenants t ON t.id=c.tenant_id`, args...))
	return saved, noRowsForBadID(err)
}

// DeleteCollection removes a collection with its tracks.
func (r *Repository) DeleteCollection(ctx context.Context, tenantID, id string) error {
	result, err := r.db.ExecContext(ctx, `DELETE FROM music_collections WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenantID, id)
	if err != nil {
		return noRowsForBadID(err)
	}
	return requireRow(result)
}

// HoldCollectionID is the collection a tenant plays on hold, or "" for the
// default music.
func (r *Repository) HoldCollectionID(ctx context.Context, tenantID string) (string, error) {
	var id string
	err := r.db.QueryRowContext(ctx, `SELECT collection_id::text FROM tenant_hold_music WHERE tenant_id=$1::uuid`, tenantID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// HoldClass is the Asterisk music class of a tenant's hold collection, or "" for
// the default music.
func (r *Repository) HoldClass(ctx context.Context, tenantID string) (string, error) {
	var tenant, key int
	err := r.db.QueryRowContext(ctx, `SELECT t.number,c.key FROM tenant_hold_music h
		JOIN music_collections c ON c.tenant_id=h.tenant_id AND c.id=h.collection_id
		JOIN tenants t ON t.id=h.tenant_id WHERE h.tenant_id=$1::uuid`, tenantID).Scan(&tenant, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return sounds.ClassName(tenant, key), nil
}

// SetHoldMusic chooses the collection a tenant plays on hold; "" goes back to the
// default. It returns sql.ErrNoRows for a collection that is not the tenant's.
func (r *Repository) SetHoldMusic(ctx context.Context, tenantID, collectionID string) error {
	if collectionID == "" {
		_, err := r.db.ExecContext(ctx, `DELETE FROM tenant_hold_music WHERE tenant_id=$1::uuid`, tenantID)
		return err
	}
	result, err := r.db.ExecContext(ctx, `INSERT INTO tenant_hold_music(tenant_id,collection_id)
		SELECT c.tenant_id,c.id FROM music_collections c WHERE c.tenant_id=$1::uuid AND c.id=$2::uuid
		ON CONFLICT (tenant_id) DO UPDATE SET collection_id=EXCLUDED.collection_id`, tenantID, collectionID)
	if err != nil {
		return noRowsForBadID(err)
	}
	return requireRow(result)
}

// PhoneEndpoints lists the PJSIP endpoints of a tenant's phones: each extension's
// softphone and its external SIP device.
func (r *Repository) PhoneEndpoints(ctx context.Context, tenantID string) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT sip_endpoint_id FROM extensions WHERE tenant_id=$1::uuid ORDER BY sip_endpoint_id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id, dialplan.ExternalEndpoint(id))
	}
	return out, rows.Err()
}

// SoundUsers names the tenant's flows and Advanced dialplan routes that play a
// prompt, e.g. "flow Sales" and "route 200". A prompt's name is unique, so finding it in
// a flow's graph is exact.
func (r *Repository) SoundUsers(ctx context.Context, tenantID, ref string) ([]string, error) {
	return r.labels(ctx, `SELECT 'flow '||name AS label FROM call_flows WHERE tenant_id=$1::uuid AND strpos(graph::text,$2)>0
		UNION SELECT 'route '||r.extension FROM dialplan_routes r JOIN dialplan_contexts c ON c.name=r.context
			JOIN dialplan_steps s ON s.route_id=r.id WHERE c.tenant_id=$1::uuid AND s.config->>'media'=$2
		ORDER BY label`, tenantID, ref)
}

// MusicUsers names the queues and the phone setting that use a tenant's
// collection, whose class is class.
func (r *Repository) MusicUsers(ctx context.Context, tenantID, collectionID, class string) ([]string, error) {
	return r.labels(ctx, `SELECT 'queue '||name AS label FROM queues WHERE tenant_id=$1::uuid AND lower(music)=lower($3)
		UNION ALL SELECT 'phone hold music' FROM tenant_hold_music WHERE tenant_id=$1::uuid AND collection_id=$2::uuid
		ORDER BY label`, tenantID, collectionID, class)
}

func (r *Repository) labels(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return nil, err
		}
		out = append(out, label)
	}
	return out, rows.Err()
}
