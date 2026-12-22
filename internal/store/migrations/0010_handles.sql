-- Each row groups nouns that take the same adjective forms. Sampling
-- uniformly over the expanded table weights languages by available pairs.
CREATE TABLE handle_pairs (
    id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    phrase text UNIQUE NOT NULL
);
INSERT INTO handle_pairs (phrase)
SELECT CASE WHEN noun_first THEN n || '-' || a ELSE a || '-' || n END
FROM (VALUES
    -- English
    (false, 'quiet mossy brisk cool bright misty gentle still snowy sandy ancient rocky wild golden green blue reddish silver sunny shaded distant high hidden leafy windy frosty calm warm clear small deep shallow soft sturdy swift silent pale dark dusky hazy glowing starry open tall little crisp copper icy steep rugged rolling cloudy stormy rainy fresh smooth dry wet wintry narrow wide winding low secret',
    'creek trail brook pine lake pond meadow valley mountain ridge forest hill field coast beach rapids waterfall stream bluff dune cliff bay tent campfire charcoal spark lantern campsite cabin grove glade path summit canyon glacier cave rock stone island cloud horizon sunset sunrise moonlight starlight breeze rainfall snowfall frost mist dew fog thunder lightning wind leaf branch twig thicket acorn cone tree oak maple spruce birch cedar grass reed flower blossom mushroom moss lichen root pebble boulder slope shore wave tide reef lagoon pool inlet marsh delta woodland hillside plateau peak ravine clearing shelter backpack compass kettle hammock rope blanket paddle canoe kayak raft boat bridge dock basin spring orchard wetland tundra pass'),
    -- German, masculine, feminine, neuter
    (false, 'stiller heller warmer kalter hoher weiter tiefer kleiner alter wilder sanfter klarer frischer ruhiger ferner dunkler', 'bach wald see berg fluss pfad felsen wind nebel teich gipfel hang strand stern mond regen schnee'),
    (false, 'stille helle warme kalte hohe weite tiefe kleine alte wilde sanfte klare frische ruhige ferne dunkle', 'quelle wiese wolke insel kiefer birke eiche tanne schlucht blume welle nacht sonne lichtung'),
    (false, 'stilles helles warmes kaltes hohes weites tiefes kleines altes wildes sanftes klares frisches ruhiges fernes dunkles', 'feuer zelt tal ufer meer feld moos gras licht holz blatt lager gebirge'),
    -- French
    (true, 'calme sauvage paisible tranquille sombre immense solitaire humide magnifique vaste vert bleu blanc froid chaud profond clair', 'lac bois vent feu ciel nuage sentier ruisseau rocher sapin arbre chemin champ sommet fleuve soleil pin'),
    (true, 'calme sauvage paisible tranquille sombre immense solitaire humide magnifique vaste verte bleue blanche froide chaude profonde', 'lune montagne plage colline source prairie brume nuit vague roche flamme mer neige cascade tente'),
    -- Spanish
    (true, 'verde azul suave brillante silvestre distante tranquilo blanco rojo oscuro dorado fresco alto profundo ligero', 'bosque lago monte pino fuego cielo campo sendero camino viento sol mar valle prado arroyo cerro'),
    (true, 'verde azul suave brillante silvestre distante tranquila blanca roja oscura dorada fresca alta profunda ligera', 'nube playa piedra fuente noche cima hoja tienda llama selva hierba niebla lluvia cascada'),
    -- Portuguese
    (true, 'verde azul suave distante calmo branco vermelho escuro dourado fresco alto profundo leve', 'pinho pinheiro fogo vento campo caminho vale riacho monte rochedo morro mato acampamento'),
    (true, 'verde azul suave distante calma branca vermelha escura dourada fresca alta profunda leve', 'estrela praia floresta nuvem folha onda trilha chuva serra pedra noite cachoeira barraca'),
    -- Italian
    (true, 'verde blu lieve brillante selvaggio tranquillo bianco rosso scuro dorato fresco alto profondo caldo', 'bosco fuoco cielo sentiero prato torrente fiume albero sasso vento campo ghiaccio mare'),
    (true, 'verde blu lieve brillante selvaggia tranquilla bianca rossa scura dorata fresca alta profonda calda', 'fiamma nuvola spiaggia foglia notte montagna sorgente collina neve tenda foresta onda pioggia'),
    -- Indonesian
    (true, 'hijau hangat putih biru merah kecil tinggi tenang sejuk luas gelap terang dingin besar dalam sunyi', 'hutan api awan sungai gunung laut danau bukit pohon batu langit pantai angin air lembah pulau tenda kabut hujan rumput'),
    -- Japanese, attributive i-adjectives
    (false, 'aoi shiroi akai kuroi takai fukai chiisai suzushii atatakai tsumetai akarui kurai hiroi furui utsukushii', 'mori kumo yama kawa ishi kaze umi mizu ki kusa iwa tani hama ike tsuki hoshi komorebi'),
    -- Mandarin, short compounds
    (false, 'bai hei hong xiao da', 'yun xi he hai shan shu shi hu'),
    (false, 'gao', 'shan shu'),
    (false, 'shen', 'hai hu')
) words(noun_first, adjectives, nouns)
CROSS JOIN LATERAL unnest(string_to_array(adjectives, ' ')) a
CROSS JOIN LATERAL unnest(string_to_array(nouns, ' ')) n
GROUP BY 1;

-- Reserve permanently, even if a workstation later disappears. AFTER
-- INSERT excludes resumes (ON CONFLICT DO UPDATE), including concurrent ones.
CREATE TABLE session_handles (session_id uuid PRIMARY KEY, handle text UNIQUE NOT NULL);
CREATE FUNCTION assign_handle(sid uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    pairs int := (SELECT max(id) FROM handle_pairs);
BEGIN
    FOR attempt IN 1..128 LOOP
        INSERT INTO session_handles
            SELECT sid, phrase || '-' || (1 + floor(random()*99)::int)
            FROM handle_pairs WHERE id = (SELECT 1 + floor(random()*pairs)::int)
            LIMIT 1
            ON CONFLICT (handle) DO NOTHING;
        IF FOUND THEN RETURN; END IF;
    END LOOP;
    RAISE EXCEPTION 'could not allocate a session handle';
END $$;

CREATE FUNCTION new_session_handle() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM assign_handle(NEW.id);
    RETURN NEW;
END $$;
CREATE TRIGGER session_handle AFTER INSERT ON sessions
    FOR EACH ROW EXECUTE FUNCTION new_session_handle();
SELECT assign_handle(id) FROM sessions;

-- The status line looks up a session's sent and delivered messages.
CREATE INDEX messages_session_sent ON messages (author_session, id);
CREATE INDEX deliveries_session_received ON deliveries (session_id, message_id);
