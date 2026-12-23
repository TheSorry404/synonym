package device

import (
	"crypto/hkdf"
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"
)

// Everything about an offer comes from one random seed. The long code carries it,
// and whoever has it can work out the rest.

const seedSize = 16

// derive makes independent secrets from a seed.
func derive(seed []byte, what string) []byte {
	key, err := hkdf.Key(sha256.New, seed, nil, "synonym "+what, 32)
	if err != nil {
		panic(err) // only for impossible lengths
	}
	return key
}

// A short code looks like 7-tiger-piano, for typing it on the same network. The
// number is public: it tells apart several machines that are waiting there. The
// words are the secret. There are only 65536 combinations, which is fine because
// the key exchange gives an attacker exactly one guess and nothing to try others
// on afterwards; the code is void after that guess.
func shortCode(seed []byte) string {
	h := derive(seed, "short code")
	return fmt.Sprintf("%d-%s-%s", 1+int(h[0])%99, words[h[1]], words[h[2]])
}

var codeForm = regexp.MustCompile(`^([1-9][0-9]?)-[a-z]+-[a-z]+$`)

// ParseCode tidies up a typed short code and returns it with its number.
func ParseCode(s string) (code, number string, ok bool) {
	s = strings.ToLower(strings.Join(strings.FieldsFunc(s, func(c rune) bool { return c == ' ' || c == '-' }), "-"))
	m := codeForm.FindStringSubmatch(s)
	if m == nil {
		return "", "", false
	}
	return s, m[1], true
}

var words = strings.Fields(`
acorn actor album amber anchor angel apple apron arrow artist atlas autumn bacon badge
bagel baker bamboo banana banjo barrel basket beach beacon beaver bench bicycle
biscuit blanket blossom bottle bridge broccoli brush bubble bucket butter cabin cactus
camera candle canyon carpet carrot castle cello cherry chess cinema circus clover
cobra cocoa comet compass copper coral cotton cricket dahlia daisy dancer desert
diamond dolphin donkey dragon drum eagle echo eclipse elbow elephant emerald engine
envelope falcon feather fiddle fig flamingo flute forest fossil fountain fox galaxy
garden garlic gecko giraffe glacier globe goblin gondola grape guitar hammer harbor
hazel helmet hermit hippo honey horizon hornet hotel iceberg igloo indigo island ivory
jacket jaguar jasmine jelly jigsaw jungle kayak kettle kitten kiwi koala ladder lagoon
lantern laptop lemon leopard library lily lion lizard lobster lotus magnet mango maple
marble market meadow melon mirror monkey moose mushroom nectar needle ninja noodle
nutmeg oasis ocean octopus olive onion opera orange orbit orchid otter oyster paddle
palace panda paper parrot peanut pelican pencil penguin pepper piano pickle pigeon
pilot pirate planet plum pocket poet pony potato prism pumpkin puzzle quartz rabbit
raccoon radar radish rainbow raven ribbon river robin robot rocket ruby saddle saffron
salmon sandal sardine saturn scarf seagull shadow sheriff silver sketch snail sofa
sparrow spider spoon squirrel starfish statue sugar sunset tango teapot temple tennis
thunder ticket tiger tomato topaz tornado toucan tractor trumpet tulip tunnel turtle
umbrella unicorn vanilla velvet village violet violin volcano waffle walnut walrus
whale willow window winter wizard yogurt zebra zipper zucchini`)
